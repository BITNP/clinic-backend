package app

import (
	"context"
	"log"
	"sync"
	"time"

	"clinic-backend/internal/changes"
)

// defaultInfraCheckInterval is used when the configured interval is not
// positive.
const defaultInfraCheckInterval = 20 * time.Second

// infraMonitor owns the latest infrastructure report. Probes run only here, on
// the configured interval; HTTP handlers read the stored copy so a request can
// never trigger a probe or a counter bump.
type infraMonitor struct {
	checks  InfrastructureChecks
	syncSvc *changes.SyncService

	mu       sync.RWMutex
	snapshot InfrastructureStatus
	ready    bool
}

func newInfraMonitor(checks InfrastructureChecks, syncSvc *changes.SyncService) *infraMonitor {
	return &infraMonitor{checks: checks, syncSvc: syncSvc}
}

// Probe runs one round, stores the report, and bumps the infrastructure
// counter. The bump is best-effort: a counter backend outage must not stop
// health reporting.
func (m *infraMonitor) Probe(ctx context.Context) InfrastructureStatus {
	status := m.checks.Check(ctx)
	if ctx.Err() != nil {
		return status
	}

	m.mu.Lock()
	m.snapshot = status
	m.ready = true
	m.mu.Unlock()

	if m.syncSvc != nil {
		bumpCtx, cancel := context.WithTimeout(context.Background(), changes.SyncBumpTimeout)
		defer cancel()
		if err := m.syncSvc.Bump(bumpCtx, changes.SyncGroupInfra); err != nil {
			log.Printf("infrastructure: bump sync counter failed: %v", err)
		}
	}
	return status
}

// Snapshot returns the last completed round. It does not probe.
func (m *infraMonitor) Snapshot() (InfrastructureStatus, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.snapshot, m.ready
}

// Run probes on each interval until ctx is cancelled. It waits before the first
// round: callers run one Probe at startup so the endpoints are ready before the
// HTTP server accepts requests.
func (m *infraMonitor) Run(ctx context.Context, interval func() time.Duration) {
	for {
		wait := defaultInfraCheckInterval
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
			m.Probe(ctx)
		}
	}
}
