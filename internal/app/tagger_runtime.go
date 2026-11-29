package app

import (
	"context"
	"fmt"
	"log"
	"sync"

	"clinic-backend/internal/agent"
	"clinic-backend/internal/agent/tagger"
	configservice "clinic-backend/internal/config/service"
	llmservice "clinic-backend/internal/llm/service"
	taggingservice "clinic-backend/internal/tagging/service"

	"github.com/cloudwego/eino/components/model"
)

// taggerGeneration is one built set of tagger pools for a resolved model.
type taggerGeneration struct {
	target      *llmservice.Target
	recordAgent taggingservice.TagAgent
	liquidMetal *taggingservice.LiquidMetalTagger
	workers     int
}

// taggerRuntimeManager keeps the record tagger on the model selected by the
// tagger policy. It implements llmservice.Consumer: Prepare builds a candidate
// generation, Activate swaps it in, and InFlight lets the switcher wait for
// running work before a graceful switch.
type taggerRuntimeManager struct {
	record   *taggingservice.RecordTagger
	tagSvc   *taggingservice.RecordTagService
	switcher *llmservice.Switcher

	mu       sync.Mutex
	settings configservice.RuntimeSettings
	prepared *taggerGeneration
	applied  *taggerGeneration
}

func newTaggerRuntimeManager(record *taggingservice.RecordTagger, tagSvc *taggingservice.RecordTagService) *taggerRuntimeManager {
	return &taggerRuntimeManager{record: record, tagSvc: tagSvc}
}

// SetSwitcher connects the manager to the policy switcher that drives it.
func (m *taggerRuntimeManager) SetSwitcher(switcher *llmservice.Switcher) {
	m.switcher = switcher
}

// Initialize stores the committed settings and applies the current policy
// before requests are served. A model that cannot be built is logged and left
// retryable; it must not prevent the backend from starting.
func (m *taggerRuntimeManager) Initialize(ctx context.Context, settings configservice.RuntimeSettings) {
	m.mu.Lock()
	m.settings = settings
	m.mu.Unlock()
	m.switcher.Start(ctx)
}

// PrepareSettings validates the tagger-wide settings that remain after the
// model configuration moved into the pool.
func (m *taggerRuntimeManager) PrepareSettings(settings configservice.RuntimeSettings) error {
	if settings.TaggerAgentPoolSize < 1 {
		return fmt.Errorf("TAGGER_AGENT_POOL_SIZE must be at least 1")
	}
	return nil
}

// ActivateSettings stores committed settings and rebuilds the generation when
// the tagger-wide pool size changed. Other settings must not reset the tagger
// sessions. The rebuild is graceful, like any other planned switch.
func (m *taggerRuntimeManager) ActivateSettings(settings configservice.RuntimeSettings) {
	m.mu.Lock()
	poolSizeChanged := m.settings.TaggerAgentPoolSize != settings.TaggerAgentPoolSize
	m.settings = settings
	m.mu.Unlock()
	if poolSizeChanged {
		m.switcher.Rebuild()
	}
}

// Prepare builds a generation for target without changing the active one. A
// nil target disables the tagger.
func (m *taggerRuntimeManager) Prepare(target *llmservice.Target) error {
	m.mu.Lock()
	settings := m.settings
	m.mu.Unlock()

	generation, err := m.build(settings, target)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.prepared = generation
	m.mu.Unlock()
	return nil
}

// Activate swaps the prepared generation in. Jobs already running keep the
// generation they read.
func (m *taggerRuntimeManager) Activate() {
	m.mu.Lock()
	generation := m.prepared
	m.prepared = nil
	m.mu.Unlock()
	if generation == nil {
		return
	}

	m.record.SetTaggers(generation.recordAgent, generation.liquidMetal, generation.workers)
	m.mu.Lock()
	m.applied = generation
	m.mu.Unlock()

	if generation.target == nil {
		log.Println("tagger disabled: the tagger model policy is empty")
		return
	}
	log.Printf(
		"tagger agent: model %q with %d sessions per tag set (context %d tokens, timeout %s)",
		generation.target.Name,
		generation.workers,
		generation.target.ContextWindow,
		generation.target.Timeout,
	)
}

// InFlight reports how many queued tag jobs are being processed.
func (m *taggerRuntimeManager) InFlight() int {
	return m.record.ActiveJobs()
}

func (m *taggerRuntimeManager) build(settings configservice.RuntimeSettings, target *llmservice.Target) (*taggerGeneration, error) {
	generation := &taggerGeneration{target: target, workers: 1}
	if target == nil {
		return generation, nil
	}
	if settings.TaggerAgentPoolSize < 1 {
		return nil, fmt.Errorf("TAGGER_AGENT_POOL_SIZE must be at least 1")
	}

	poolConfig := tagger.PoolConfig{
		Size:          settings.TaggerAgentPoolSize,
		Timeout:       target.Timeout,
		ContextTokens: target.ContextWindow,
		Options:       taggerCallOptions(target),
	}
	modelConfig := agent.ChatModelConfig{
		APIKey:          target.APIKey,
		BaseURL:         target.BaseURL,
		Model:           target.Model,
		ReasoningEffort: string(target.ReasoningEffort),
		Timeout:         target.Timeout,
	}
	factory := agent.NewChatModelFactory(context.Background(), modelConfig)

	recordPool, err := tagger.NewPool(
		poolConfig,
		taggingservice.RecordTagSet(m.tagSvc),
		factory,
	)
	if err != nil {
		return nil, fmt.Errorf("build record tagger pool: %w", err)
	}

	liquidMetalSet, err := taggingservice.LiquidMetalTagSet()
	if err != nil {
		return nil, fmt.Errorf("build liquid metal tag set: %w", err)
	}
	liquidMetalPool, err := tagger.NewPool(poolConfig, liquidMetalSet, factory)
	if err != nil {
		return nil, fmt.Errorf("build liquid metal tagger pool: %w", err)
	}

	generation.recordAgent = recordPool
	generation.liquidMetal = taggingservice.NewLiquidMetalTagger(liquidMetalPool, liquidMetalSet)
	generation.workers = recordPool.Size()
	return generation, nil
}

// taggerCallOptions keeps sampling deterministic for ordinary models and lets
// reasoning models use their provider defaults.
func taggerCallOptions(target *llmservice.Target) []model.Option {
	if target.ReasoningEffort != "" {
		return nil
	}
	return []model.Option{model.WithTemperature(0)}
}
