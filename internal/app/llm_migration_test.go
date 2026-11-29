package app

import (
	"testing"

	configmodel "clinic-backend/internal/config/model"
	configservice "clinic-backend/internal/config/service"
	"clinic-backend/internal/database"
	llmmodel "clinic-backend/internal/llm/model"
	llmservice "clinic-backend/internal/llm/service"
	"clinic-backend/internal/testutil"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func setupMigrationDB(t *testing.T) (*configservice.ConfigService, *llmservice.Manager, *gorm.DB, *database.DB) {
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
	if err := db.AutoMigrate(
		&configmodel.ClinicConfigGroup{},
		&configmodel.ClinicConfigItem{},
		&llmmodel.ClinicLLMModel{},
		&llmmodel.ClinicLLMPolicyItem{},
	); err != nil {
		t.Fatalf("migrate models: %v", err)
	}

	raw := testutil.RawDB(t, db)
	runtimeFile := testutil.WriteRuntimeSettingsFile(t, testutil.RuntimeSettingsValues())
	configSvc := configservice.NewConfigServiceWithRuntimeSettingsFile(raw, runtimeFile)
	if err := configSvc.EnsureRuntimeSettings(); err != nil {
		t.Fatalf("seed runtime settings: %v", err)
	}
	return configSvc, llmservice.NewManager(raw), db, raw
}

func seedLegacyTaggerSettings(t *testing.T, configSvc *configservice.ConfigService, values map[string]string) {
	t.Helper()

	catalog, err := configSvc.ListCatalog()
	if err != nil {
		t.Fatalf("list catalog: %v", err)
	}
	if len(catalog.Groups) == 0 {
		t.Fatal("no config group to attach legacy settings")
	}
	for name, value := range values {
		if _, err := configSvc.CreateItem(configservice.CreateItemInput{
			Name:        name,
			Value:       value,
			ValueType:   configmodel.ConfigValueTypeString,
			DisplayName: name,
			RoleLevel:   configmodel.ConfigRoleLevelSuperAdmin,
			GroupID:     catalog.Groups[0].ID,
		}); err != nil {
			t.Fatalf("create legacy setting %s: %v", name, err)
		}
	}
}

func completeLegacyTaggerSettings() map[string]string {
	return map[string]string{
		"TAGGER_LLM_API_KEY":    "legacy-key",
		"TAGGER_LLM_BASE_URL":   "https://ai.example/v1",
		"TAGGER_LLM_MODEL":      "legacy-model",
		"TAGGER_CONTEXT_TOKENS": "24000",
		"TAGGER_TIMEOUT":        "12s",
	}
}

func countLegacyTaggerSettings(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var count int64
	if err := db.Model(&configmodel.ClinicConfigItem{}).
		Where("name IN ?", legacyTaggerSettingNames).
		Count(&count).Error; err != nil {
		t.Fatalf("count legacy settings: %v", err)
	}
	return count
}

func TestMigrateLegacyTaggerSettingsCreatesModel(t *testing.T) {
	configSvc, llmSvc, db, raw := setupMigrationDB(t)
	seedLegacyTaggerSettings(t, configSvc, completeLegacyTaggerSettings())

	if err := migrateLegacyTaggerSettings(configSvc, llmSvc, raw); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	models, err := llmSvc.ListModels()
	if err != nil {
		t.Fatalf("list models: %v", err)
	}
	if len(models) != 1 {
		t.Fatalf("models = %d, want 1", len(models))
	}
	model := models[0]
	if model.Name != "legacy-model" || model.APIKey != "legacy-key" ||
		model.BaseURL != "https://ai.example/v1" || model.Model != "legacy-model" {
		t.Errorf("migrated model = %+v", model)
	}
	if got := model.EffectiveContextWindow(); got != 24000 {
		t.Errorf("context window = %d, want 24000", got)
	}
	if got := model.EffectiveTimeout().Seconds(); got != 12 {
		t.Errorf("timeout = %vs, want 12s", got)
	}

	policies, err := llmSvc.Policies()
	if err != nil {
		t.Fatalf("list policies: %v", err)
	}
	if len(policies) != 1 || len(policies[0].ModelIDs) != 1 || policies[0].ModelIDs[0] != model.ID {
		t.Errorf("policy = %#v, want tagger [%d]", policies, model.ID)
	}
	if got := countLegacyTaggerSettings(t, db); got != 0 {
		t.Errorf("legacy settings remaining = %d, want 0", got)
	}

	// The migration is idempotent.
	if err := migrateLegacyTaggerSettings(configSvc, llmSvc, raw); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	models, err = llmSvc.ListModels()
	if err != nil {
		t.Fatalf("list models after second run: %v", err)
	}
	if len(models) != 1 {
		t.Errorf("models after second run = %d, want 1", len(models))
	}
}

func TestMigrateLegacyTaggerSettingsIncompleteConfig(t *testing.T) {
	configSvc, llmSvc, db, raw := setupMigrationDB(t)
	seedLegacyTaggerSettings(t, configSvc, map[string]string{
		"TAGGER_LLM_API_KEY":    "",
		"TAGGER_LLM_BASE_URL":   "https://ai.example/v1",
		"TAGGER_LLM_MODEL":      "legacy-model",
		"TAGGER_CONTEXT_TOKENS": "24000",
		"TAGGER_TIMEOUT":        "12s",
	})

	if err := migrateLegacyTaggerSettings(configSvc, llmSvc, raw); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	models, err := llmSvc.ListModels()
	if err != nil {
		t.Fatalf("list models: %v", err)
	}
	if len(models) != 0 {
		t.Errorf("models = %d, want 0 for an incomplete legacy config", len(models))
	}
	if got := countLegacyTaggerSettings(t, db); got != 0 {
		t.Errorf("legacy settings remaining = %d, want 0", got)
	}
}

func TestMigrateLegacyTaggerSettingsKeepsConfiguredModels(t *testing.T) {
	configSvc, llmSvc, db, raw := setupMigrationDB(t)
	existing, err := llmSvc.CreateModel(llmservice.CreateModelInput{
		Name:    "current",
		APIKey:  "current-key",
		BaseURL: "https://current.example/v1",
		Model:   "current-model",
	})
	if err != nil {
		t.Fatalf("create current model: %v", err)
	}
	seedLegacyTaggerSettings(t, configSvc, completeLegacyTaggerSettings())

	if err := migrateLegacyTaggerSettings(configSvc, llmSvc, raw); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	models, err := llmSvc.ListModels()
	if err != nil {
		t.Fatalf("list models: %v", err)
	}
	if len(models) != 1 || models[0].ID != existing.ID {
		t.Fatalf("models = %#v, want the pre-configured model only", models)
	}
	policies, err := llmSvc.Policies()
	if err != nil {
		t.Fatalf("list policies: %v", err)
	}
	if len(policies[0].ModelIDs) != 0 {
		t.Errorf("policy = %#v, want an empty policy", policies[0])
	}
	if got := countLegacyTaggerSettings(t, db); got != 0 {
		t.Errorf("legacy settings remaining = %d, want 0", got)
	}
}

func TestMigrateLegacyTaggerSettingsWithoutLegacyItems(t *testing.T) {
	configSvc, llmSvc, db, raw := setupMigrationDB(t)

	if err := migrateLegacyTaggerSettings(configSvc, llmSvc, raw); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	models, err := llmSvc.ListModels()
	if err != nil {
		t.Fatalf("list models: %v", err)
	}
	if len(models) != 0 {
		t.Errorf("models = %d, want 0", len(models))
	}
	if got := countLegacyTaggerSettings(t, db); got != 0 {
		t.Errorf("legacy settings = %d, want 0", got)
	}
}
