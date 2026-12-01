package app

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"clinic-backend/internal/changes"
)

// fakeInfraSyncStore keeps counters in memory so the monitor tests need no Redis.
type fakeInfraSyncStore struct {
	mu       sync.Mutex
	counters map[string]int64
}

func newFakeInfraSyncStore() *fakeInfraSyncStore {
	return &fakeInfraSyncStore{counters: map[string]int64{}}
}

func (f *fakeInfraSyncStore) Incr(_ context.Context, key string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counters[key]++
	return f.counters[key], nil
}

func (f *fakeInfraSyncStore) Get(_ context.Context, keys []string) (map[string]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int64, len(keys))
	for _, key := range keys {
		out[key] = f.counters[key]
	}
	return out, nil
}

func infraCounter(t *testing.T, svc *changes.SyncService) int64 {
	t.Helper()
	snapshot, err := svc.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("snapshot sync counters: %v", err)
	}
	return snapshot[changes.SyncGroupInfra]
}

func TestInfraMonitorProbeStoresReportAndBumpsCounter(t *testing.T) {
	var probes atomic.Int32
	checks := InfrastructureChecks{
		Postgres:      func(context.Context) error { probes.Add(1); return nil },
		DatabaseState: func(context.Context) (string, bool) { return "postgres", true },
	}
	syncSvc := changes.NewSyncService(newFakeInfraSyncStore())
	monitor := newInfraMonitor(checks, syncSvc)

	status := monitor.Probe(context.Background())
	if status.Postgres.Status != "up" || !status.DatabaseReady {
		t.Fatalf("unexpected report: %+v", status)
	}
	if status.CheckedAt.IsZero() {
		t.Fatal("checked_at was not set")
	}
	stored, ready := monitor.Snapshot()
	if !ready || !stored.CheckedAt.Equal(status.CheckedAt) {
		t.Fatalf("stored report = %+v, ready %t", stored, ready)
	}
	if got := infraCounter(t, syncSvc); got != 1 {
		t.Errorf("infra counter = %d, want 1", got)
	}
	if probes.Load() != 1 {
		t.Errorf("probes = %d, want 1", probes.Load())
	}
}

func TestInfraMonitorSnapshotDoesNotProbeOrBump(t *testing.T) {
	var probes atomic.Int32
	checks := InfrastructureChecks{Postgres: func(context.Context) error { probes.Add(1); return nil }}
	syncSvc := changes.NewSyncService(newFakeInfraSyncStore())
	monitor := newInfraMonitor(checks, syncSvc)

	monitor.Probe(context.Background())
	for range 3 {
		if _, ready := monitor.Snapshot(); !ready {
			t.Fatal("snapshot is not ready after the first probe")
		}
	}
	if probes.Load() != 1 {
		t.Errorf("probes = %d, want 1", probes.Load())
	}
	if got := infraCounter(t, syncSvc); got != 1 {
		t.Errorf("infra counter = %d, want 1", got)
	}
}

func TestInfraMonitorRunProbesOnInterval(t *testing.T) {
	var probes atomic.Int32
	checks := InfrastructureChecks{Postgres: func(context.Context) error { probes.Add(1); return nil }}
	syncSvc := changes.NewSyncService(newFakeInfraSyncStore())
	monitor := newInfraMonitor(checks, syncSvc)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go monitor.Run(ctx, func() time.Duration { return 5 * time.Millisecond })

	deadline := time.Now().Add(2 * time.Second)
	for infraCounter(t, syncSvc) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("rounds did not run: probes=%d", probes.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
}
