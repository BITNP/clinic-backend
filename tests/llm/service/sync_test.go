package service_test

import (
	"context"
	"sync"
	"testing"

	"clinic-backend/internal/changes"
)

// fakeSyncStore keeps counters in memory so the health tests do not need Redis.
type fakeSyncStore struct {
	mu       sync.Mutex
	counters map[string]int64
}

func newFakeSyncStore() *fakeSyncStore {
	return &fakeSyncStore{counters: map[string]int64{}}
}

func (f *fakeSyncStore) Incr(_ context.Context, key string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counters[key]++
	return f.counters[key], nil
}

func (f *fakeSyncStore) Get(_ context.Context, keys []string) (map[string]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int64, len(keys))
	for _, key := range keys {
		out[key] = f.counters[key]
	}
	return out, nil
}

func TestCheckAllBumpsModelCounter(t *testing.T) {
	service, _ := setupPoolDB(t)
	syncSvc := changes.NewSyncService(newFakeSyncStore())
	service.SetSyncService(syncSvc)

	server := chatServer(t)
	mustCreateProviderModel(t, service, "first", server.URL)
	mustCreateProviderModel(t, service, "second", server.URL)

	ctx := context.Background()
	service.CheckAll(ctx)
	first, err := syncSvc.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot after first round: %v", err)
	}
	// One bump per model, because each check advances last_checked_at.
	if got := first[changes.SyncGroupModel]; got != 2 {
		t.Errorf("model counter after one round = %d, want 2", got)
	}

	service.CheckAll(ctx)
	second, err := syncSvc.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot after second round: %v", err)
	}
	if got := second[changes.SyncGroupModel]; got != 4 {
		t.Errorf("model counter after two rounds = %d, want 4", got)
	}
	if got := second[changes.SyncGroupRecord]; got != 0 {
		t.Errorf("record counter = %d, want 0", got)
	}
}
