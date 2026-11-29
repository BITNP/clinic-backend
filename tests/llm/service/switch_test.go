package service_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	llmservice "clinic-backend/internal/llm/service"
)

// fakeConsumer records the generations a switcher builds and activates.
type fakeConsumer struct {
	mu          sync.Mutex
	prepared    []*llmservice.Target
	active      *llmservice.Target
	activations int
	inFlight    int
	failFor     map[string]bool
	activated   chan uint
}

func newFakeConsumer() *fakeConsumer {
	return &fakeConsumer{
		failFor:   make(map[string]bool),
		activated: make(chan uint, 16),
	}
}

func (c *fakeConsumer) Prepare(target *llmservice.Target) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if target != nil && c.failFor[target.Name] {
		c.prepared = append(c.prepared, nil)
		return errors.New("cannot prepare " + target.Name)
	}
	c.prepared = append(c.prepared, target)
	return nil
}

func (c *fakeConsumer) Activate() {
	c.mu.Lock()
	var activated uint
	if target := c.prepared[len(c.prepared)-1]; target != nil {
		value := *target
		c.active = &value
		activated = value.ModelID
	} else {
		c.active = nil
	}
	c.activations++
	c.mu.Unlock()
	c.activated <- activated
}

func (c *fakeConsumer) InFlight() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inFlight
}

func (c *fakeConsumer) setInFlight(value int) {
	c.mu.Lock()
	c.inFlight = value
	c.mu.Unlock()
}

func (c *fakeConsumer) failOn(names ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, name := range names {
		c.failFor[name] = true
	}
}

func (c *fakeConsumer) snapshot() (active *llmservice.Target, activations int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		return nil, c.activations
	}
	value := *c.active
	return &value, c.activations
}

func (c *fakeConsumer) preparedNames() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	names := make([]string, 0, len(c.prepared))
	for _, target := range c.prepared {
		if target == nil {
			names = append(names, "")
			continue
		}
		names = append(names, target.Name)
	}
	return names
}

func startSwitcher(t *testing.T, service *llmservice.Manager, consumer *fakeConsumer) (*llmservice.Switcher, context.CancelFunc) {
	t.Helper()
	switcher, err := service.SetConsumer(llmservice.ConsumerTagger, consumer)
	if err != nil {
		t.Fatalf("set consumer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	switcher.Start(ctx)
	return switcher, cancel
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func TestSwitcherUsesFirstPolicyModel(t *testing.T) {
	service, _ := setupPoolDB(t)
	first := mustCreateModel(t, service, "first")
	second := mustCreateModel(t, service, "second")
	if err := service.ReplacePolicy(llmservice.ConsumerTagger, []uint{first.ID, second.ID}); err != nil {
		t.Fatalf("replace policy: %v", err)
	}

	consumer := newFakeConsumer()
	switcher, cancel := startSwitcher(t, service, consumer)
	defer cancel()

	active, activations := consumer.snapshot()
	if activations != 1 {
		t.Fatalf("activations = %d, want 1", activations)
	}
	if active == nil || active.ModelID != first.ID {
		t.Fatalf("active = %#v, want model %d", active, first.ID)
	}
	if current := switcher.Current(); current == nil || current.ModelID != first.ID {
		t.Fatalf("current = %#v, want model %d", current, first.ID)
	}
}

func TestSwitcherWaitsForInFlightWork(t *testing.T) {
	service, _ := setupPoolDB(t)
	first := mustCreateModel(t, service, "first")
	second := mustCreateModel(t, service, "second")
	if err := service.ReplacePolicy(llmservice.ConsumerTagger, []uint{first.ID}); err != nil {
		t.Fatalf("replace policy: %v", err)
	}

	consumer := newFakeConsumer()
	_, cancel := startSwitcher(t, service, consumer)
	defer cancel()

	consumer.setInFlight(1)
	if err := service.ReplacePolicy(llmservice.ConsumerTagger, []uint{second.ID}); err != nil {
		t.Fatalf("replace policy: %v", err)
	}

	time.Sleep(5 * switchPollWait())
	if _, activations := consumer.snapshot(); activations != 1 {
		t.Fatalf("activations = %d while work is in flight, want 1", activations)
	}
	if active, _ := consumer.snapshot(); active == nil || active.ModelID != first.ID {
		t.Fatalf("active = %#v, want model %d while draining", active, first.ID)
	}

	consumer.setInFlight(0)
	waitFor(t, 2*time.Second, func() bool {
		active, activations := consumer.snapshot()
		return activations == 2 && active != nil && active.ModelID == second.ID
	})
}

func TestSwitcherSwitchesImmediatelyWhenActiveModelIsDown(t *testing.T) {
	service, _ := setupPoolDB(t)
	firstServer := chatServer(t)
	secondServer := chatServer(t)
	first := mustCreateProviderModel(t, service, "first", firstServer.URL)
	second := mustCreateProviderModel(t, service, "second", secondServer.URL)
	if err := service.ReplacePolicy(llmservice.ConsumerTagger, []uint{first.ID}); err != nil {
		t.Fatalf("replace policy: %v", err)
	}

	consumer := newFakeConsumer()
	_, cancel := startSwitcher(t, service, consumer)
	defer cancel()

	consumer.setInFlight(1)
	firstServer.Close()

	if err := service.ReplacePolicy(llmservice.ConsumerTagger, []uint{first.ID, second.ID}); err != nil {
		t.Fatalf("replace policy: %v", err)
	}
	service.CheckAll(context.Background())

	waitFor(t, 2*time.Second, func() bool {
		active, activations := consumer.snapshot()
		return activations >= 2 && active != nil && active.ModelID == second.ID
	})
}

func TestSwitcherFallsBackWhenPreparationFails(t *testing.T) {
	service, _ := setupPoolDB(t)
	first := mustCreateModel(t, service, "first")
	second := mustCreateModel(t, service, "second")
	if err := service.ReplacePolicy(llmservice.ConsumerTagger, []uint{first.ID, second.ID}); err != nil {
		t.Fatalf("replace policy: %v", err)
	}

	consumer := newFakeConsumer()
	consumer.failOn("first")
	_, cancel := startSwitcher(t, service, consumer)
	defer cancel()

	active, activations := consumer.snapshot()
	if activations != 1 {
		t.Fatalf("activations = %d, want 1", activations)
	}
	if active == nil || active.ModelID != second.ID {
		t.Fatalf("active = %#v, want fallback model %d", active, second.ID)
	}
}

func TestSwitcherDisablesConsumerWhenPolicyIsEmpty(t *testing.T) {
	service, _ := setupPoolDB(t)
	model := mustCreateModel(t, service, "model")
	if err := service.ReplacePolicy(llmservice.ConsumerTagger, []uint{model.ID}); err != nil {
		t.Fatalf("replace policy: %v", err)
	}

	consumer := newFakeConsumer()
	_, cancel := startSwitcher(t, service, consumer)
	defer cancel()

	if err := service.ReplacePolicy(llmservice.ConsumerTagger, nil); err != nil {
		t.Fatalf("clear policy: %v", err)
	}

	waitFor(t, 2*time.Second, func() bool {
		active, activations := consumer.snapshot()
		return activations == 2 && active == nil
	})
}

func TestSwitcherRebuildsWithoutModelChange(t *testing.T) {
	service, _ := setupPoolDB(t)
	model := mustCreateModel(t, service, "model")
	if err := service.ReplacePolicy(llmservice.ConsumerTagger, []uint{model.ID}); err != nil {
		t.Fatalf("replace policy: %v", err)
	}

	consumer := newFakeConsumer()
	switcher, cancel := startSwitcher(t, service, consumer)
	defer cancel()

	switcher.Rebuild()
	waitFor(t, 2*time.Second, func() bool {
		_, activations := consumer.snapshot()
		return activations == 2
	})
}

func TestSwitcherKeepsGenerationWhenPreparationFails(t *testing.T) {
	service, _ := setupPoolDB(t)
	first := mustCreateModel(t, service, "first")
	second := mustCreateModel(t, service, "second")
	if err := service.ReplacePolicy(llmservice.ConsumerTagger, []uint{first.ID}); err != nil {
		t.Fatalf("replace policy: %v", err)
	}

	consumer := newFakeConsumer()
	_, cancel := startSwitcher(t, service, consumer)
	defer cancel()

	consumer.failOn("first", "second")
	if err := service.ReplacePolicy(llmservice.ConsumerTagger, []uint{second.ID}); err != nil {
		t.Fatalf("replace policy: %v", err)
	}

	time.Sleep(5 * switchPollWait())
	active, activations := consumer.snapshot()
	if activations != 1 || active == nil || active.ModelID != first.ID {
		t.Fatalf("active = %#v, activations = %d; want unchanged model %d", active, activations, first.ID)
	}
	if names := consumer.preparedNames(); len(names) < 2 {
		t.Fatalf("prepared = %v, want a failed preparation attempt", names)
	}
}

func switchPollWait() time.Duration {
	return 200 * time.Millisecond
}
