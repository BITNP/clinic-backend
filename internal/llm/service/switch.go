package service

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
	"time"

	llmmodel "clinic-backend/internal/llm/model"
)

const (
	// switchDrainPollInterval is how often a graceful switch re-checks in-flight
	// work.
	switchDrainPollInterval = 200 * time.Millisecond
	// switchDrainTimeout bounds how long a graceful switch waits for in-flight
	// work before it switches anyway.
	switchDrainTimeout = 60 * time.Second
)

// Consumer is a component that runs work against the active pool model.
type Consumer interface {
	// Prepare builds a generation for target without changing active work. A
	// nil target means the consumer has no model and must be disabled.
	Prepare(target *Target) error
	// Activate swaps the prepared generation in. Work already running keeps the
	// generation it holds.
	Activate()
	// InFlight reports the number of work units using the active generation.
	InFlight() int
}

// Switcher keeps one consumer on the model selected by its policy. A model
// change is graceful: the candidate generation is built first and swapped in
// only after in-flight work drains. A down active model is replaced
// immediately.
type Switcher struct {
	manager  *Manager
	consumer string
	target   Consumer
	kick     chan struct{}
	force    atomic.Bool

	mu      sync.Mutex
	active  *Target
	applied bool
}

// Start applies the current policy synchronously and then keeps the consumer
// up to date until ctx is cancelled.
func (s *Switcher) Start(ctx context.Context) {
	s.apply(ctx)
	go s.run(ctx)
}

// Reevaluate asks the switcher to apply the current policy.
func (s *Switcher) Reevaluate() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// Rebuild asks the switcher to rebuild the active generation even when the
// resolved model did not change. Tagger-wide settings use it.
func (s *Switcher) Rebuild() {
	s.force.Store(true)
	s.Reevaluate()
}

// Resolve returns the model the consumer policy selects right now.
func (s *Switcher) Resolve() (*Target, error) {
	return s.manager.ResolveTarget(s.consumer)
}

// Current returns a copy of the model the consumer was last switched to.
func (s *Switcher) Current() *Target {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil {
		return nil
	}
	current := *s.active
	return &current
}

func (s *Switcher) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.kick:
			s.apply(ctx)
		}
	}
}

// apply resolves the policy and switches the consumer when needed. It runs on
// one goroutine at a time: Start applies once before run begins.
func (s *Switcher) apply(ctx context.Context) {
	force := s.force.Swap(false)

	models, err := s.manager.policyModels(s.consumer)
	if err != nil {
		log.Printf("llm pool: resolve %s policy failed: %v", s.consumer, err)
		return
	}
	target := s.manager.chooseTarget(models)
	if !force && s.isApplied(target) {
		return
	}

	active, applied := s.snapshotState()
	immediate := !applied || active == nil || s.manager.HealthOf(active.ModelID).Status == HealthDown
	prepared, buildErr := s.prepare(target, models)
	if buildErr != nil {
		log.Printf("llm pool: %s cannot build a generation for model %s: %v", s.consumer, targetName(target), buildErr)
		return
	}

	previous := s.Current()
	if !immediate && !s.drain(ctx) {
		// A newer policy change arrived while draining; let the loop re-apply it.
		s.Reevaluate()
		return
	}

	s.target.Activate()
	s.setApplied(prepared)

	switch {
	case prepared == nil:
		log.Printf("llm pool: %s disabled (policy has no usable model)", s.consumer)
	case previous == nil:
		log.Printf("llm pool: %s using model %q", s.consumer, prepared.Name)
	case immediate && s.manager.HealthOf(previous.ModelID).Status == HealthDown:
		log.Printf("llm pool: %s switched from %q (down) to %q", s.consumer, previous.Name, prepared.Name)
	case !sameTarget(*previous, *prepared):
		log.Printf("llm pool: %s switched from %q to %q after in-flight work drained", s.consumer, previous.Name, prepared.Name)
	default:
		log.Printf("llm pool: %s rebuilt model %q generation", s.consumer, prepared.Name)
	}
}

// prepare builds a candidate generation. When the preferred model cannot be
// built, later policy models are tried so one bad record cannot stop a working
// consumer.
func (s *Switcher) prepare(target *Target, models []llmmodel.ClinicLLMModel) (*Target, error) {
	firstErr := s.target.Prepare(target)
	if firstErr == nil {
		return target, nil
	}
	log.Printf("llm pool: %s cannot prepare model %s: %v", s.consumer, targetName(target), firstErr)

	for _, model := range models {
		if target != nil && model.ID == target.ModelID {
			continue
		}
		candidate := targetFromModel(model)
		if err := s.target.Prepare(&candidate); err == nil {
			log.Printf("llm pool: %s using fallback model %q", s.consumer, candidate.Name)
			return &candidate, nil
		}
	}
	return nil, firstErr
}

// drain waits until the consumer has no in-flight work. It reports false when
// a newer policy change superseded this switch or the context ended.
func (s *Switcher) drain(ctx context.Context) bool {
	if s.target.InFlight() == 0 {
		return true
	}

	timeout := time.NewTimer(switchDrainTimeout)
	defer timeout.Stop()
	poll := time.NewTicker(switchDrainPollInterval)
	defer poll.Stop()

	for {
		select {
		case <-ctx.Done():
			return false
		case <-s.kick:
			return false
		case <-poll.C:
			if s.target.InFlight() == 0 {
				return true
			}
		case <-timeout.C:
			log.Printf(
				"llm pool: %s switched with %d in-flight jobs after %s drain timeout",
				s.consumer,
				s.target.InFlight(),
				switchDrainTimeout,
			)
			return true
		}
	}
}

// snapshotState returns the active target and whether one was ever applied.
func (s *Switcher) snapshotState() (*Target, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil {
		return nil, s.applied
	}
	value := *s.active
	return &value, s.applied
}

func (s *Switcher) isApplied(target *Target) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.applied {
		return false
	}
	if s.active == nil || target == nil {
		return s.active == nil && target == nil
	}
	return sameTarget(*s.active, *target)
}

func (s *Switcher) setApplied(target *Target) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if target == nil {
		s.active = nil
	} else {
		value := *target
		s.active = &value
	}
	s.applied = true
}

func sameTarget(a, b Target) bool {
	return a == b
}

func targetName(target *Target) string {
	if target == nil {
		return "(none)"
	}
	return target.Name
}
