package app

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	configservice "clinic-backend/internal/config/service"
	"clinic-backend/internal/database"
	llmservice "clinic-backend/internal/llm/service"
)

// legacyTaggerSettingNames are the model settings that moved into the LLM
// model pool. They are read once and removed after the migration.
var legacyTaggerSettingNames = []string{
	"TAGGER_LLM_API_KEY",
	"TAGGER_LLM_BASE_URL",
	"TAGGER_LLM_MODEL",
	"TAGGER_CONTEXT_TOKENS",
	"TAGGER_TIMEOUT",
}

// migrateLegacyTaggerSettings moves the superseded tagger model settings into
// the model pool. It is idempotent: a model is only created when the pool is
// empty and the legacy values describe a complete configuration, and the
// legacy items are removed either way.
func migrateLegacyTaggerSettings(
	configSvc *configservice.ConfigService,
	llmSvc *llmservice.Manager,
	db *database.DB,
) error {
	legacy, err := loadLegacyTaggerSettings(db)
	if err != nil {
		return err
	}
	if len(legacy) == 0 {
		return nil
	}

	if err := adoptLegacyTaggerModel(llmSvc, legacy); err != nil {
		return err
	}

	for _, name := range legacyTaggerSettingNames {
		if _, exists := legacy[name]; !exists {
			continue
		}
		var id uint
		if err := db.QueryRow("SELECT id FROM clinic_config_item WHERE name = $1", name).Scan(&id); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return fmt.Errorf("find legacy setting %s: %w", name, err)
		}
		if err := configSvc.DeleteItem(id); err != nil && !errors.Is(err, configservice.ErrConfigItemNotFound) {
			return fmt.Errorf("remove legacy setting %s: %w", name, err)
		}
		log.Printf("config: removed legacy tagger setting %s", name)
	}
	return nil
}

// adoptLegacyTaggerModel seeds the model pool from the legacy values. When a
// model is already configured, the legacy values are only removed.
func adoptLegacyTaggerModel(llmSvc *llmservice.Manager, legacy map[string]string) error {
	models, err := llmSvc.ListModels()
	if err != nil {
		return err
	}
	if len(models) > 0 {
		log.Printf(
			"llm pool: keeping %d configured model(s); the legacy tagger settings are only removed",
			len(models),
		)
		return nil
	}

	apiKey := strings.TrimSpace(legacy["TAGGER_LLM_API_KEY"])
	baseURL := strings.TrimSpace(legacy["TAGGER_LLM_BASE_URL"])
	modelName := strings.TrimSpace(legacy["TAGGER_LLM_MODEL"])
	if apiKey == "" || baseURL == "" || modelName == "" {
		log.Println(
			"llm pool: legacy tagger settings are incomplete; add a model and a tagger policy to enable tagging",
		)
		return nil
	}

	created, err := llmSvc.CreateModel(llmservice.CreateModelInput{
		Name:           modelName,
		APIKey:         apiKey,
		BaseURL:        baseURL,
		Model:          modelName,
		ContextWindow:  legacyContextWindow(legacy["TAGGER_CONTEXT_TOKENS"]),
		TimeoutSeconds: legacyTimeoutSeconds(legacy["TAGGER_TIMEOUT"]),
	})
	if err != nil {
		return fmt.Errorf("create model from legacy tagger settings: %w", err)
	}
	if err := llmSvc.ReplacePolicy(llmservice.ConsumerTagger, []uint{created.ID}); err != nil {
		return fmt.Errorf("set tagger policy from legacy settings: %w", err)
	}
	log.Printf("llm pool: migrated tagger model %q from the legacy settings", created.Name)
	return nil
}

func loadLegacyTaggerSettings(db *database.DB) (map[string]string, error) {
	args := make([]any, len(legacyTaggerSettingNames))
	for i, name := range legacyTaggerSettingNames {
		args[i] = name
	}
	rows, err := db.Query(
		"SELECT name, value FROM clinic_config_item WHERE name IN ("+
			database.Placeholders(1, len(legacyTaggerSettingNames))+")",
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("load legacy tagger settings: %w", err)
	}
	defer rows.Close()

	values := make(map[string]string, len(legacyTaggerSettingNames))
	for rows.Next() {
		var name, value string
		if err := rows.Scan(&name, &value); err != nil {
			return nil, fmt.Errorf("scan legacy tagger setting: %w", err)
		}
		values[name] = value
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load legacy tagger settings: %w", err)
	}
	return values, nil
}

// legacyContextWindow converts the removed context setting. Invalid values
// fall back to the model default.
func legacyContextWindow(raw string) *int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || value <= 0 {
		return nil
	}
	return &value
}

// legacyTimeoutSeconds converts the removed timeout setting. Invalid values
// fall back to the model default.
func legacyTimeoutSeconds(raw string) *int {
	duration, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || duration <= 0 {
		return nil
	}
	seconds := int(duration.Seconds())
	if seconds <= 0 {
		return nil
	}
	return &seconds
}
