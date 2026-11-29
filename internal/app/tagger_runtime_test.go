package app

import (
	"context"
	"strings"
	"testing"
	"time"

	configservice "clinic-backend/internal/config/service"
	llmmodel "clinic-backend/internal/llm/model"
	llmservice "clinic-backend/internal/llm/service"
	taggingservice "clinic-backend/internal/tagging/service"
	"clinic-backend/internal/testutil"

	"github.com/cloudwego/eino/components/model"
)

func newTestTaggerRuntime(t *testing.T) *taggerRuntimeManager {
	t.Helper()
	db := testutil.SetupTagTestDB(t)
	tagSvc := taggingservice.NewRecordTagService(testutil.RawDB(t, db))
	if _, err := tagSvc.SeedDefault(); err != nil {
		t.Fatalf("seed default tag: %v", err)
	}
	if err := tagSvc.SeedCatalog(); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
	if err := tagSvc.Load(); err != nil {
		t.Fatalf("load tags: %v", err)
	}
	recordTagger := taggingservice.NewRecordTagger(nil, testutil.RawDB(t, db), tagSvc)
	return newTaggerRuntimeManager(recordTagger, tagSvc)
}

func testTaggerTarget(modelID uint) *llmservice.Target {
	return &llmservice.Target{
		ModelID:       modelID,
		Name:          "primary",
		APIKey:        "key",
		BaseURL:       "https://example.com/v1",
		Model:         "test-model",
		ContextWindow: 16000,
		Timeout:       10 * time.Second,
	}
}

func TestTaggerRuntimeBuildsAndActivatesTarget(t *testing.T) {
	manager := newTestTaggerRuntime(t)
	manager.settings = configservice.RuntimeSettings{TaggerAgentPoolSize: 2}

	target := testTaggerTarget(7)
	if err := manager.Prepare(target); err != nil {
		t.Fatalf("prepare target: %v", err)
	}
	manager.Activate()

	if manager.applied == nil || manager.applied.target == nil {
		t.Fatal("no generation was applied")
	}
	if got := manager.applied.target.ModelID; got != 7 {
		t.Errorf("applied model = %d, want 7", got)
	}
	if got := manager.applied.workers; got != 2 {
		t.Errorf("applied workers = %d, want 2", got)
	}
	if manager.prepared != nil {
		t.Error("prepared generation was not consumed")
	}
	if got := manager.InFlight(); got != 0 {
		t.Errorf("in-flight jobs = %d, want 0", got)
	}

	if err := manager.Prepare(nil); err != nil {
		t.Fatalf("prepare disabled: %v", err)
	}
	manager.Activate()
	if manager.applied == nil || manager.applied.target != nil {
		t.Fatal("tagger was not disabled")
	}
	if _, err := manager.record.Tag(context.Background(), "text"); err == nil ||
		!strings.Contains(err.Error(), "no tag agent") {
		t.Fatalf("tag error = %v, want no tag agent", err)
	}
}

func TestTaggerRuntimePrepareValidation(t *testing.T) {
	manager := newTestTaggerRuntime(t)
	manager.settings = configservice.RuntimeSettings{TaggerAgentPoolSize: 0}

	if err := manager.Prepare(testTaggerTarget(1)); err == nil ||
		!strings.Contains(err.Error(), "TAGGER_AGENT_POOL_SIZE") {
		t.Fatalf("prepare error = %v, want pool size error", err)
	}

	if err := manager.PrepareSettings(configservice.RuntimeSettings{TaggerAgentPoolSize: 0}); err == nil {
		t.Fatal("PrepareSettings accepted a zero pool size")
	}
	if err := manager.PrepareSettings(configservice.RuntimeSettings{TaggerAgentPoolSize: 1}); err != nil {
		t.Fatalf("PrepareSettings rejected a valid pool size: %v", err)
	}
}

func TestTaggerCallOptions(t *testing.T) {
	plain := model.GetCommonOptions(nil, taggerCallOptions(testTaggerTarget(1))...)
	if plain.Temperature == nil || *plain.Temperature != 0 {
		t.Fatalf("temperature = %v, want 0 for ordinary models", plain.Temperature)
	}

	reasoning := testTaggerTarget(1)
	reasoning.ReasoningEffort = llmmodel.ReasoningEffortHigh
	if options := taggerCallOptions(reasoning); len(options) != 0 {
		t.Fatalf("options = %d, want none for reasoning models", len(options))
	}
}

func newTestTaggerRuntimeWithSwitcher(t *testing.T, poolSize int) (*taggerRuntimeManager, context.CancelFunc) {
	t.Helper()
	db := testutil.SetupTagTestDB(t)
	if err := db.AutoMigrate(&llmmodel.ClinicLLMModel{}, &llmmodel.ClinicLLMPolicyItem{}); err != nil {
		t.Fatalf("migrate llm models: %v", err)
	}
	raw := testutil.RawDB(t, db)

	tagSvc := taggingservice.NewRecordTagService(raw)
	if _, err := tagSvc.SeedDefault(); err != nil {
		t.Fatalf("seed default tag: %v", err)
	}
	if err := tagSvc.SeedCatalog(); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
	if err := tagSvc.Load(); err != nil {
		t.Fatalf("load tags: %v", err)
	}

	llmSvc := llmservice.NewManager(raw)
	model, err := llmSvc.CreateModel(llmservice.CreateModelInput{
		Name:    "primary",
		APIKey:  "key",
		BaseURL: "https://example.com/v1",
		Model:   "test-model",
	})
	if err != nil {
		t.Fatalf("create model: %v", err)
	}
	if err := llmSvc.ReplacePolicy(llmservice.ConsumerTagger, []uint{model.ID}); err != nil {
		t.Fatalf("replace policy: %v", err)
	}

	manager := newTaggerRuntimeManager(
		taggingservice.NewRecordTagger(nil, raw, tagSvc),
		tagSvc,
	)
	switcher, err := llmSvc.SetConsumer(llmservice.ConsumerTagger, manager)
	if err != nil {
		t.Fatalf("set consumer: %v", err)
	}
	manager.SetSwitcher(switcher)

	ctx, cancel := context.WithCancel(context.Background())
	manager.Initialize(ctx, configservice.RuntimeSettings{TaggerAgentPoolSize: poolSize})
	return manager, cancel
}

func TestTaggerSettingsRebuildOnlyOnPoolSizeChange(t *testing.T) {
	manager, cancel := newTestTaggerRuntimeWithSwitcher(t, 2)
	defer cancel()

	if manager.applied == nil || manager.applied.workers != 2 {
		t.Fatalf("initial generation = %#v, want 2 workers", manager.applied)
	}
	initial := manager.applied

	// Unrelated runtime settings must not reset the active sessions.
	manager.ActivateSettings(configservice.RuntimeSettings{
		TaggerAgentPoolSize:         2,
		LLMModelHealthCheckInterval: time.Minute,
	})
	time.Sleep(300 * time.Millisecond)
	if manager.applied != initial {
		t.Fatal("tagger generation was rebuilt for an unrelated settings change")
	}

	// A pool-size change rebuilds the generation with the new worker count.
	manager.ActivateSettings(configservice.RuntimeSettings{TaggerAgentPoolSize: 3})
	deadline := time.Now().Add(2 * time.Second)
	for {
		manager.mu.Lock()
		applied := manager.applied
		manager.mu.Unlock()
		if applied != initial && applied != nil && applied.workers == 3 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("generation was not rebuilt for a pool-size change: %#v", applied)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
