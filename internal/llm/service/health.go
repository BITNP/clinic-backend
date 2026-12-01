package service

import (
	"context"
	"log"
	"sync"
	"time"

	"clinic-backend/internal/agent"
	"clinic-backend/internal/changes"
	llmmodel "clinic-backend/internal/llm/model"
)

const (
	// healthCheckConcurrency bounds concurrent provider probes.
	healthCheckConcurrency = 4
	// healthErrorMaxChars bounds the provider error kept for the admin page.
	healthErrorMaxChars = 512
	// defaultHealthCheckInterval is used when no interval is configured.
	defaultHealthCheckInterval = time.Minute
)

// HealthStatus is the last observed connectivity of one model.
type HealthStatus string

const (
	// HealthUnknown means the model has not been checked since the process
	// started or since its configuration changed.
	HealthUnknown HealthStatus = "unknown"
	// HealthUp means the last check reached the provider successfully.
	HealthUp HealthStatus = "up"
	// HealthDown means the last check failed.
	HealthDown HealthStatus = "down"
)

// Health is the connectivity snapshot of one model.
type Health struct {
	Status    HealthStatus `json:"status"`
	CheckedAt *time.Time   `json:"checked_at"`
	Error     string       `json:"error,omitempty"`
}

// HealthOf returns the last known connectivity of a model.
func (m *Manager) HealthOf(id uint) Health {
	m.mu.RLock()
	defer m.mu.RUnlock()
	health, ok := m.health[id]
	if !ok {
		return Health{Status: HealthUnknown}
	}
	return health
}

// HealthSnapshot returns a copy of the connectivity state of every model.
func (m *Manager) HealthSnapshot() map[uint]Health {
	m.mu.RLock()
	defer m.mu.RUnlock()
	snapshot := make(map[uint]Health, len(m.health))
	for id, health := range m.health {
		snapshot[id] = health
	}
	return snapshot
}

// CheckModel probes one model immediately and records the result.
func (m *Manager) CheckModel(ctx context.Context, id uint) (Health, error) {
	model, err := m.GetModel(id)
	if err != nil {
		return Health{}, err
	}
	return m.checkModel(ctx, model), nil
}

// CheckAll probes every configured model and re-evaluates consumer policies.
func (m *Manager) CheckAll(ctx context.Context) {
	models, err := m.ListModels()
	if err != nil {
		log.Printf("llm pool: list models for health check failed: %v", err)
		return
	}

	var wait sync.WaitGroup
	slots := make(chan struct{}, healthCheckConcurrency)
	for _, model := range models {
		wait.Add(1)
		go func(model llmmodel.ClinicLLMModel) {
			defer wait.Done()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				return
			}
			m.checkModel(ctx, model)
		}(model)
	}
	wait.Wait()

	if ctx.Err() != nil {
		return
	}
	m.notifySwitchers()
}

// Run probes every configured model once immediately and then on the interval
// returned by interval. The getter is read after each round so configuration
// changes apply without a restart.
func (m *Manager) Run(ctx context.Context, interval func() time.Duration) {
	m.CheckAll(ctx)
	for {
		wait := defaultHealthCheckInterval
		if interval != nil {
			if configured := interval(); configured > 0 {
				wait = configured
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		m.CheckAll(ctx)
	}
}

// checkModel probes one model. Results that arrive after the model changed are
// discarded so an edited configuration is never reported with an old verdict.
func (m *Manager) checkModel(ctx context.Context, model llmmodel.ClinicLLMModel) Health {
	revision := m.revisionOf(model.ID)
	timeout := model.EffectiveTimeout()
	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	err := agent.CheckConnection(checkCtx, agent.ChatModelConfig{
		APIKey:          model.APIKey,
		BaseURL:         model.BaseURL,
		Model:           model.Model,
		ReasoningEffort: reasoningEffortOf(model),
		Timeout:         timeout,
	})
	checkedAt := time.Now()
	health := Health{Status: HealthUp, CheckedAt: &checkedAt}
	if err != nil {
		health.Status = HealthDown
		health.Error = truncate(cleanHealthError(err), healthErrorMaxChars)
	}

	m.mu.Lock()
	if m.revisions[model.ID] != revision {
		m.mu.Unlock()
		return health
	}
	previous := m.health[model.ID]
	m.health[model.ID] = health
	if _, err := m.db.Exec(
		"UPDATE clinic_llm_model SET last_checked_at = $1 WHERE id = $2",
		checkedAt, model.ID,
	); err != nil {
		log.Printf("llm pool: store last check time for model %q failed: %v", model.Name, err)
	}
	m.mu.Unlock()

	// The stored verdict and timestamp changed even when the status did not.
	m.bumpSyncCounter()

	if previous.Status != health.Status {
		if health.Status == HealthDown {
			log.Printf("llm pool: model %q is unavailable: %s", model.Name, health.Error)
		} else {
			log.Printf("llm pool: model %q is available", model.Name)
		}
	}
	return health
}

// bumpSyncCounter tells clients the pool's stored health and check time moved.
// It is best-effort: a counter backend outage must never fail a check.
func (m *Manager) bumpSyncCounter() {
	if m.syncSvc == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), changes.SyncBumpTimeout)
	defer cancel()
	if err := m.syncSvc.Bump(ctx, changes.SyncGroupModel); err != nil {
		log.Printf("llm pool: bump sync counter failed: %v", err)
	}
}

func (m *Manager) revisionOf(id uint) uint64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.revisions[id]
}

// invalidateHealth forgets the last verdict and rejects checks that started
// before the configuration change.
func (m *Manager) invalidateHealth(id uint) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.revisions[id]++
	delete(m.health, id)
	if _, err := m.db.Exec(
		"UPDATE clinic_llm_model SET last_checked_at = NULL WHERE id = $1",
		id,
	); err != nil {
		log.Printf("llm pool: clear last check time for model %d failed: %v", id, err)
	}
}

func reasoningEffortOf(model llmmodel.ClinicLLMModel) string {
	if model.ReasoningEffort == nil {
		return ""
	}
	return string(*model.ReasoningEffort)
}

func cleanHealthError(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func truncate(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit]) + "…"
}
