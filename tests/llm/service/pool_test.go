package service_test

import (
	"errors"
	"testing"
	"time"

	llmmodel "clinic-backend/internal/llm/model"
	llmservice "clinic-backend/internal/llm/service"
	"clinic-backend/internal/testutil"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func setupPoolDB(t *testing.T) (*llmservice.Manager, *gorm.DB) {
	t.Helper()

	db, err := gorm.Open(sqlite.Open(":memory:?_fk=1"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql database: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&llmmodel.ClinicLLMModel{}, &llmmodel.ClinicLLMPolicyItem{}); err != nil {
		t.Fatalf("migrate llm models: %v", err)
	}
	return llmservice.NewManager(testutil.RawDB(t, db)), db
}

func intPtr(value int) *int {
	return &value
}

func stringPtr(value string) *string {
	return &value
}

func TestCreateModelStoresNullableFields(t *testing.T) {
	service, _ := setupPoolDB(t)

	created, err := service.CreateModel(llmservice.CreateModelInput{
		Name:    "primary",
		APIKey:  "secret",
		BaseURL: "https://ai.example/v1",
		Model:   "qwen3.8-flash",
	})
	if err != nil {
		t.Fatalf("create model: %v", err)
	}
	if created.ReasoningEffort != nil || created.ContextWindow != nil || created.TimeoutSeconds != nil {
		t.Fatalf("nullable fields = %#v, want nil", created)
	}
	if got := created.EffectiveContextWindow(); got != 32000 {
		t.Errorf("effective context window = %d, want 32000", got)
	}
	if got := created.EffectiveTimeout(); got != 30*time.Second {
		t.Errorf("effective timeout = %s, want 30s", got)
	}

	stored, err := service.GetModel(created.ID)
	if err != nil {
		t.Fatalf("get model: %v", err)
	}
	if stored.APIKey != "secret" {
		t.Errorf("stored API key = %q, want secret", stored.APIKey)
	}
	if stored.Name != "primary" {
		t.Errorf("stored name = %q, want primary", stored.Name)
	}
}

func TestCreateModelAcceptsOptionalFields(t *testing.T) {
	service, _ := setupPoolDB(t)

	created, err := service.CreateModel(llmservice.CreateModelInput{
		Name:            "reasoning",
		APIKey:          "secret",
		BaseURL:         "http://localhost:11434/v1",
		Model:           "deepseek-r1",
		ReasoningEffort: stringPtr("HIGH"),
		ContextWindow:   intPtr(64000),
		TimeoutSeconds:  intPtr(90),
	})
	if err != nil {
		t.Fatalf("create model: %v", err)
	}
	if created.ReasoningEffort == nil || *created.ReasoningEffort != llmmodel.ReasoningEffortHigh {
		t.Errorf("reasoning effort = %v, want high", created.ReasoningEffort)
	}
	if got := created.EffectiveContextWindow(); got != 64000 {
		t.Errorf("context window = %d, want 64000", got)
	}
	if got := created.EffectiveTimeout(); got != 90*time.Second {
		t.Errorf("timeout = %s, want 90s", got)
	}
}

func TestCreateModelValidation(t *testing.T) {
	service, _ := setupPoolDB(t)

	cases := []struct {
		name  string
		input llmservice.CreateModelInput
	}{
		{"empty name", llmservice.CreateModelInput{APIKey: "key", BaseURL: "https://example.com", Model: "m"}},
		{"empty base url", llmservice.CreateModelInput{Name: "n", APIKey: "key", Model: "m"}},
		{"non-http base url", llmservice.CreateModelInput{Name: "n", APIKey: "key", BaseURL: "ai.example/v1", Model: "m"}},
		{"empty model", llmservice.CreateModelInput{Name: "n", APIKey: "key", BaseURL: "https://example.com"}},
		{"invalid reasoning effort", llmservice.CreateModelInput{Name: "n", APIKey: "key", BaseURL: "https://example.com", Model: "m", ReasoningEffort: stringPtr("extreme")}},
		{"zero context window", llmservice.CreateModelInput{Name: "n", APIKey: "key", BaseURL: "https://example.com", Model: "m", ContextWindow: intPtr(0)}},
		{"zero timeout", llmservice.CreateModelInput{Name: "n", APIKey: "key", BaseURL: "https://example.com", Model: "m", TimeoutSeconds: intPtr(0)}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := service.CreateModel(tc.input); !errors.Is(err, llmservice.ErrLLMInvalidInput) {
				t.Fatalf("error = %v, want ErrLLMInvalidInput", err)
			}
		})
	}
}

func TestCreateModelRejectsDuplicateName(t *testing.T) {
	service, _ := setupPoolDB(t)
	first := llmservice.CreateModelInput{Name: "same", APIKey: "key", BaseURL: "https://example.com", Model: "m"}
	if _, err := service.CreateModel(first); err != nil {
		t.Fatalf("create first model: %v", err)
	}
	if _, err := service.CreateModel(first); !errors.Is(err, llmservice.ErrModelNameTaken) {
		t.Fatalf("error = %v, want ErrModelNameTaken", err)
	}
}

func TestUpdateModelKeepsOrClearsAPIKey(t *testing.T) {
	service, _ := setupPoolDB(t)
	created, err := service.CreateModel(llmservice.CreateModelInput{
		Name: "model", APIKey: "original", BaseURL: "https://example.com", Model: "m",
	})
	if err != nil {
		t.Fatalf("create model: %v", err)
	}

	kept, err := service.UpdateModel(created.ID, llmservice.UpdateModelInput{
		Name:    "model",
		BaseURL: "https://example.com",
		Model:   "m2",
	})
	if err != nil {
		t.Fatalf("update without api key: %v", err)
	}
	if kept.APIKey != "original" {
		t.Errorf("api key = %q, want original", kept.APIKey)
	}
	if kept.Model != "m2" {
		t.Errorf("model = %q, want m2", kept.Model)
	}

	replaced, err := service.UpdateModel(created.ID, llmservice.UpdateModelInput{
		Name:    "model",
		APIKey:  stringPtr("replacement"),
		BaseURL: "https://example.com",
		Model:   "m2",
	})
	if err != nil {
		t.Fatalf("update with api key: %v", err)
	}
	if replaced.APIKey != "replacement" {
		t.Errorf("api key = %q, want replacement", replaced.APIKey)
	}

	cleared, err := service.UpdateModel(created.ID, llmservice.UpdateModelInput{
		Name:           "model",
		APIKey:         stringPtr(""),
		BaseURL:        "https://example.com",
		Model:          "m2",
		ContextWindow:  intPtr(16000),
		TimeoutSeconds: intPtr(45),
	})
	if err != nil {
		t.Fatalf("update clearing api key: %v", err)
	}
	if cleared.APIKey != "" {
		t.Errorf("api key = %q, want empty", cleared.APIKey)
	}
	if got := cleared.EffectiveContextWindow(); got != 16000 {
		t.Errorf("context window = %d, want 16000", got)
	}
	if got := cleared.EffectiveTimeout(); got != 45*time.Second {
		t.Errorf("timeout = %s, want 45s", got)
	}
}

func TestReplacePolicyStoresOrder(t *testing.T) {
	service, _ := setupPoolDB(t)
	first := mustCreateModel(t, service, "first")
	second := mustCreateModel(t, service, "second")

	if err := service.ReplacePolicy(llmservice.ConsumerTagger, []uint{second.ID, first.ID}); err != nil {
		t.Fatalf("replace policy: %v", err)
	}

	policies, err := service.Policies()
	if err != nil {
		t.Fatalf("list policies: %v", err)
	}
	if len(policies) != 1 {
		t.Fatalf("policies = %d, want 1", len(policies))
	}
	policy := policies[0]
	if policy.Consumer != llmservice.ConsumerTagger {
		t.Errorf("consumer = %q, want tagger", policy.Consumer)
	}
	if len(policy.ModelIDs) != 2 || policy.ModelIDs[0] != second.ID || policy.ModelIDs[1] != first.ID {
		t.Errorf("model ids = %v, want [%d %d]", policy.ModelIDs, second.ID, first.ID)
	}
	if policy.ActiveModelID == nil || *policy.ActiveModelID != second.ID {
		t.Errorf("active model = %v, want %d", policy.ActiveModelID, second.ID)
	}

	if err := service.ReplacePolicy(llmservice.ConsumerTagger, nil); err != nil {
		t.Fatalf("clear policy: %v", err)
	}
	policies, err = service.Policies()
	if err != nil {
		t.Fatalf("list cleared policies: %v", err)
	}
	if len(policies[0].ModelIDs) != 0 || policies[0].ActiveModelID != nil {
		t.Errorf("cleared policy = %#v, want empty", policies[0])
	}
}

func TestReplacePolicyValidation(t *testing.T) {
	service, _ := setupPoolDB(t)
	model := mustCreateModel(t, service, "model")

	cases := []struct {
		name     string
		consumer string
		ids      []uint
		want     error
	}{
		{"unknown consumer", "unknown", []uint{model.ID}, llmservice.ErrConsumerUnknown},
		{"unknown model", llmservice.ConsumerTagger, []uint{model.ID + 99}, llmservice.ErrModelNotFound},
		{"duplicate model", llmservice.ConsumerTagger, []uint{model.ID, model.ID}, llmservice.ErrLLMInvalidInput},
		{"zero model", llmservice.ConsumerTagger, []uint{0}, llmservice.ErrLLMInvalidInput},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := service.ReplacePolicy(tc.consumer, tc.ids); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestDeleteModelRejectsPolicyReference(t *testing.T) {
	service, _ := setupPoolDB(t)
	model := mustCreateModel(t, service, "referenced")
	if err := service.ReplacePolicy(llmservice.ConsumerTagger, []uint{model.ID}); err != nil {
		t.Fatalf("replace policy: %v", err)
	}

	if err := service.DeleteModel(model.ID); !errors.Is(err, llmservice.ErrModelInUse) {
		t.Fatalf("error = %v, want ErrModelInUse", err)
	}

	if err := service.ReplacePolicy(llmservice.ConsumerTagger, nil); err != nil {
		t.Fatalf("clear policy: %v", err)
	}
	if err := service.DeleteModel(model.ID); err != nil {
		t.Fatalf("delete unreferenced model: %v", err)
	}
	if _, err := service.GetModel(model.ID); !errors.Is(err, llmservice.ErrModelNotFound) {
		t.Fatalf("error = %v, want ErrModelNotFound", err)
	}
	if err := service.DeleteModel(model.ID); !errors.Is(err, llmservice.ErrModelNotFound) {
		t.Fatalf("second delete error = %v, want ErrModelNotFound", err)
	}
}

func TestResolveTargetUsesPolicyOrder(t *testing.T) {
	service, _ := setupPoolDB(t)
	first := mustCreateModel(t, service, "first")
	second := mustCreateModel(t, service, "second")
	third := mustCreateModel(t, service, "third")
	if err := service.ReplacePolicy(llmservice.ConsumerTagger, []uint{first.ID, second.ID, third.ID}); err != nil {
		t.Fatalf("replace policy: %v", err)
	}

	target, err := service.ResolveTarget(llmservice.ConsumerTagger)
	if err != nil {
		t.Fatalf("resolve target: %v", err)
	}
	if target == nil || target.ModelID != first.ID {
		t.Fatalf("target = %#v, want model %d", target, first.ID)
	}
	if target.ContextWindow != 32000 || target.Timeout != 30*time.Second {
		t.Errorf("target defaults = %d/%s, want 32000/30s", target.ContextWindow, target.Timeout)
	}

	if err := service.ReplacePolicy(llmservice.ConsumerTagger, nil); err != nil {
		t.Fatalf("clear policy: %v", err)
	}
	target, err = service.ResolveTarget(llmservice.ConsumerTagger)
	if err != nil {
		t.Fatalf("resolve empty policy: %v", err)
	}
	if target != nil {
		t.Fatalf("target = %#v, want nil", target)
	}
}

func mustCreateModel(t *testing.T, service *llmservice.Manager, name string) llmmodel.ClinicLLMModel {
	t.Helper()
	created, err := service.CreateModel(llmservice.CreateModelInput{
		Name:    name,
		APIKey:  "key",
		BaseURL: "https://example.com/v1",
		Model:   name,
	})
	if err != nil {
		t.Fatalf("create model %s: %v", name, err)
	}
	return created
}
