package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"clinic-backend/internal/changes"
	"clinic-backend/internal/database"
	llmmodel "clinic-backend/internal/llm/model"
)

var (
	// ErrModelNotFound is returned when no configured model matches the id.
	ErrModelNotFound = errors.New("llm model not found")
	// ErrModelNameTaken is returned when a model name is already in use.
	ErrModelNameTaken = errors.New("llm model name already taken")
	// ErrModelInUse is returned when a model is still listed in a policy.
	ErrModelInUse = errors.New("llm model is used by a consumer policy")
	// ErrConsumerUnknown is returned for an unrecognized policy consumer.
	ErrConsumerUnknown = errors.New("unknown llm policy consumer")
	// ErrLLMInvalidInput is returned when a model or policy field is invalid.
	ErrLLMInvalidInput = errors.New("invalid llm model input")
)

const (
	// ConsumerTagger is the record tagger's model policy.
	ConsumerTagger = "tagger"

	modelColumns      = "id, name, api_key, base_url, model, reasoning_effort, context_window, timeout_seconds, last_checked_at"
	maxModelNameChars = 128
	maxBaseURLChars   = 512
	maxModelChars     = 128
	maxContextWindow  = 1_000_000
	maxTimeoutSeconds = 24 * 60 * 60
)

// knownConsumers lists the consumers that own a model policy.
var knownConsumers = []string{ConsumerTagger}

// IsKnownConsumer reports whether name is a supported policy consumer.
func IsKnownConsumer(name string) bool {
	for _, consumer := range knownConsumers {
		if consumer == name {
			return true
		}
	}
	return false
}

// KnownConsumers returns the supported policy consumer names.
func KnownConsumers() []string {
	return append([]string(nil), knownConsumers...)
}

// Manager owns the configured models, consumer policies, and the runtime
// connectivity state used for failover.
type Manager struct {
	db      *database.DB
	syncSvc *changes.SyncService

	mu        sync.RWMutex
	health    map[uint]Health
	revisions map[uint]uint64
	switchers map[string]*Switcher
}

// NewManager builds a model pool manager.
func NewManager(db *database.DB) *Manager {
	return &Manager{
		db:        db,
		health:    make(map[uint]Health),
		revisions: make(map[uint]uint64),
		switchers: make(map[string]*Switcher),
	}
}

// SetSyncService wires the change counter bumped after every health check so
// clients can redirect their model-pool refresh instead of polling it.
// Callers must set it before Run starts.
func (m *Manager) SetSyncService(syncSvc *changes.SyncService) {
	m.syncSvc = syncSvc
}

// Target is a resolved model configuration for one consumer.
type Target struct {
	ModelID         uint
	Name            string
	APIKey          string
	BaseURL         string
	Model           string
	ReasoningEffort llmmodel.ReasoningEffort
	ContextWindow   int
	Timeout         time.Duration
}

// PolicyView is the ordered policy of one consumer.
type PolicyView struct {
	Consumer      string `json:"consumer"`
	ModelIDs      []uint `json:"model_ids"`
	ActiveModelID *uint  `json:"active_model_id"`
}

// CreateModelInput carries the fields accepted when creating a model.
type CreateModelInput struct {
	Name            string
	APIKey          string
	BaseURL         string
	Model           string
	ReasoningEffort *string
	ContextWindow   *int
	TimeoutSeconds  *int
}

// UpdateModelInput replaces the editable fields of a model. A nil APIKey keeps
// the stored key.
type UpdateModelInput struct {
	Name            string
	APIKey          *string
	BaseURL         string
	Model           string
	ReasoningEffort *string
	ContextWindow   *int
	TimeoutSeconds  *int
}

// GetModel returns one configured model.
func (m *Manager) GetModel(id uint) (llmmodel.ClinicLLMModel, error) {
	model, err := scanModel(m.db.QueryRow(
		"SELECT "+modelColumns+" FROM clinic_llm_model WHERE id = $1",
		id,
	))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return llmmodel.ClinicLLMModel{}, ErrModelNotFound
		}
		return llmmodel.ClinicLLMModel{}, fmt.Errorf("get llm model %d: %w", id, err)
	}
	return model, nil
}

// ListModels returns every configured model in creation order.
func (m *Manager) ListModels() ([]llmmodel.ClinicLLMModel, error) {
	rows, err := m.db.Query("SELECT " + modelColumns + " FROM clinic_llm_model ORDER BY id ASC")
	if err != nil {
		return nil, fmt.Errorf("list llm models: %w", err)
	}
	defer rows.Close()

	models := make([]llmmodel.ClinicLLMModel, 0)
	for rows.Next() {
		model, err := scanModel(rows)
		if err != nil {
			return nil, fmt.Errorf("scan llm model: %w", err)
		}
		models = append(models, model)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list llm models: %w", err)
	}
	return models, nil
}

// CreateModel validates and stores a new model.
func (m *Manager) CreateModel(in CreateModelInput) (llmmodel.ClinicLLMModel, error) {
	values, err := normalizeModelValues(in.Name, in.BaseURL, in.Model, in.ReasoningEffort, in.ContextWindow, in.TimeoutSeconds)
	if err != nil {
		return llmmodel.ClinicLLMModel{}, err
	}

	created, err := scanModel(m.db.QueryRow(
		`INSERT INTO clinic_llm_model (name, api_key, base_url, model, reasoning_effort, context_window, timeout_seconds)
		 VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+modelColumns,
		values.name, in.APIKey, values.baseURL, values.model,
		values.effort, values.contextWindow, values.timeoutSeconds,
	))
	if err != nil {
		if database.IsUniqueViolation(err) {
			return llmmodel.ClinicLLMModel{}, ErrModelNameTaken
		}
		return llmmodel.ClinicLLMModel{}, fmt.Errorf("create llm model: %w", err)
	}
	m.notifySwitchers()
	return created, nil
}

// UpdateModel replaces the editable fields of an existing model.
func (m *Manager) UpdateModel(id uint, in UpdateModelInput) (llmmodel.ClinicLLMModel, error) {
	existing, err := m.GetModel(id)
	if err != nil {
		return llmmodel.ClinicLLMModel{}, err
	}
	values, err := normalizeModelValues(in.Name, in.BaseURL, in.Model, in.ReasoningEffort, in.ContextWindow, in.TimeoutSeconds)
	if err != nil {
		return llmmodel.ClinicLLMModel{}, err
	}
	apiKey := existing.APIKey
	if in.APIKey != nil {
		apiKey = *in.APIKey
	}

	updated, err := scanModel(m.db.QueryRow(
		`UPDATE clinic_llm_model
		 SET name = $1, api_key = $2, base_url = $3, model = $4,
		     reasoning_effort = $5, context_window = $6, timeout_seconds = $7,
		     last_checked_at = NULL
		 WHERE id = $8
		 RETURNING `+modelColumns,
		values.name, apiKey, values.baseURL, values.model,
		values.effort, values.contextWindow, values.timeoutSeconds, id,
	))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return llmmodel.ClinicLLMModel{}, ErrModelNotFound
		}
		if database.IsUniqueViolation(err) {
			return llmmodel.ClinicLLMModel{}, ErrModelNameTaken
		}
		return llmmodel.ClinicLLMModel{}, fmt.Errorf("update llm model %d: %w", id, err)
	}
	m.invalidateHealth(id)
	m.notifySwitchers()
	return updated, nil
}

// DeleteModel removes a model that no policy references.
func (m *Manager) DeleteModel(id uint) error {
	err := database.WithTx(context.Background(), m.db.DB, func(tx *sql.Tx) error {
		var referenceCount int64
		if err := tx.QueryRow(
			"SELECT COUNT(*) FROM clinic_llm_policy_item WHERE model_id = $1",
			id,
		).Scan(&referenceCount); err != nil {
			return fmt.Errorf("count llm policy references: %w", err)
		}
		if referenceCount > 0 {
			return ErrModelInUse
		}

		result, err := tx.Exec("DELETE FROM clinic_llm_model WHERE id = $1", id)
		if err != nil {
			if isForeignKeyViolation(err) {
				return ErrModelInUse
			}
			return fmt.Errorf("delete llm model %d: %w", id, err)
		}
		deleted, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count deleted llm models: %w", err)
		}
		if deleted == 0 {
			return ErrModelNotFound
		}
		return nil
	})
	if err != nil {
		return err
	}
	m.invalidateHealth(id)
	m.notifySwitchers()
	return nil
}

// Policies returns the ordered policy of every supported consumer.
func (m *Manager) Policies() ([]PolicyView, error) {
	views := make([]PolicyView, 0, len(knownConsumers))
	for _, consumer := range knownConsumers {
		items, err := m.policyItems(consumer)
		if err != nil {
			return nil, err
		}
		view := PolicyView{Consumer: consumer, ModelIDs: make([]uint, 0, len(items))}
		for _, item := range items {
			view.ModelIDs = append(view.ModelIDs, item.ModelID)
		}
		target, err := m.ResolveTarget(consumer)
		if err != nil {
			return nil, err
		}
		if target != nil {
			modelID := target.ModelID
			view.ActiveModelID = &modelID
		}
		views = append(views, view)
	}
	return views, nil
}

// ReplacePolicy stores modelIDs as the ordered policy of consumer.
func (m *Manager) ReplacePolicy(consumer string, modelIDs []uint) error {
	if !IsKnownConsumer(consumer) {
		return ErrConsumerUnknown
	}
	seen := make(map[uint]struct{}, len(modelIDs))
	for _, id := range modelIDs {
		if id == 0 {
			return fmt.Errorf("%w: model id is required", ErrLLMInvalidInput)
		}
		if _, exists := seen[id]; exists {
			return fmt.Errorf("%w: duplicate model %d", ErrLLMInvalidInput, id)
		}
		seen[id] = struct{}{}
	}

	err := database.WithTx(context.Background(), m.db.DB, func(tx *sql.Tx) error {
		for _, id := range modelIDs {
			var existingID uint
			if err := tx.QueryRow("SELECT id FROM clinic_llm_model WHERE id = $1", id).Scan(&existingID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrModelNotFound
				}
				return fmt.Errorf("get llm model %d: %w", id, err)
			}
		}
		if _, err := tx.Exec("DELETE FROM clinic_llm_policy_item WHERE consumer = $1", consumer); err != nil {
			return fmt.Errorf("clear llm policy %s: %w", consumer, err)
		}
		for position, id := range modelIDs {
			if _, err := tx.Exec(
				"INSERT INTO clinic_llm_policy_item (consumer, model_id, position) VALUES ($1, $2, $3)",
				consumer, id, position,
			); err != nil {
				return fmt.Errorf("insert llm policy %s model %d: %w", consumer, id, err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	m.notifySwitchers()
	return nil
}

// ResolveTarget returns the model a consumer should use now: the first policy
// model whose last check is not down. When every model is down the first
// policy model is returned so a recovered provider is retried. An empty policy
// returns a nil target.
func (m *Manager) ResolveTarget(consumer string) (*Target, error) {
	if !IsKnownConsumer(consumer) {
		return nil, ErrConsumerUnknown
	}
	models, err := m.policyModels(consumer)
	if err != nil {
		return nil, err
	}
	return m.chooseTarget(models), nil
}

// policyModels returns the consumer's policy models in priority order.
func (m *Manager) policyModels(consumer string) ([]llmmodel.ClinicLLMModel, error) {
	items, err := m.policyItems(consumer)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}

	models, err := m.ListModels()
	if err != nil {
		return nil, err
	}
	byID := make(map[uint]llmmodel.ClinicLLMModel, len(models))
	for _, model := range models {
		byID[model.ID] = model
	}
	ordered := make([]llmmodel.ClinicLLMModel, 0, len(items))
	for _, item := range items {
		if model, ok := byID[item.ModelID]; ok {
			ordered = append(ordered, model)
		}
	}
	return ordered, nil
}

func (m *Manager) policyItems(consumer string) ([]llmmodel.ClinicLLMPolicyItem, error) {
	rows, err := m.db.Query(
		"SELECT id, consumer, model_id, position FROM clinic_llm_policy_item WHERE consumer = $1 ORDER BY position ASC",
		consumer,
	)
	if err != nil {
		return nil, fmt.Errorf("list llm policy %s: %w", consumer, err)
	}
	defer rows.Close()

	items := make([]llmmodel.ClinicLLMPolicyItem, 0)
	for rows.Next() {
		var item llmmodel.ClinicLLMPolicyItem
		if err := rows.Scan(&item.ID, &item.Consumer, &item.ModelID, &item.Position); err != nil {
			return nil, fmt.Errorf("scan llm policy %s: %w", consumer, err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list llm policy %s: %w", consumer, err)
	}
	return items, nil
}

func (m *Manager) chooseTarget(models []llmmodel.ClinicLLMModel) *Target {
	if len(models) == 0 {
		return nil
	}
	chosen := models[0]
	for _, candidate := range models {
		if m.HealthOf(candidate.ID).Status != HealthDown {
			chosen = candidate
			break
		}
	}
	target := targetFromModel(chosen)
	return &target
}

// SetConsumer registers a consumer so policy, model, and health changes are
// applied to it. Callers must start the returned switcher.
func (m *Manager) SetConsumer(consumer string, c Consumer) (*Switcher, error) {
	if !IsKnownConsumer(consumer) {
		return nil, ErrConsumerUnknown
	}
	if c == nil {
		return nil, fmt.Errorf("%w: consumer is required", ErrLLMInvalidInput)
	}
	switcher := &Switcher{
		manager:  m,
		consumer: consumer,
		target:   c,
		kick:     make(chan struct{}, 1),
	}
	m.mu.Lock()
	m.switchers[consumer] = switcher
	m.mu.Unlock()
	return switcher, nil
}

func (m *Manager) notifySwitchers() {
	m.mu.RLock()
	switchers := make([]*Switcher, 0, len(m.switchers))
	for _, switcher := range m.switchers {
		switchers = append(switchers, switcher)
	}
	m.mu.RUnlock()

	for _, switcher := range switchers {
		switcher.Reevaluate()
	}
}

func targetFromModel(model llmmodel.ClinicLLMModel) Target {
	target := Target{
		ModelID:       model.ID,
		Name:          model.Name,
		APIKey:        model.APIKey,
		BaseURL:       model.BaseURL,
		Model:         model.Model,
		ContextWindow: model.EffectiveContextWindow(),
		Timeout:       model.EffectiveTimeout(),
	}
	if model.ReasoningEffort != nil {
		target.ReasoningEffort = *model.ReasoningEffort
	}
	return target
}

type modelValues struct {
	name           string
	baseURL        string
	model          string
	effort         sql.NullString
	contextWindow  sql.NullInt64
	timeoutSeconds sql.NullInt64
}

func normalizeModelValues(
	name string,
	baseURL string,
	modelName string,
	reasoningEffort *string,
	contextWindow *int,
	timeoutSeconds *int,
) (modelValues, error) {
	values := modelValues{
		name:    strings.TrimSpace(name),
		baseURL: strings.TrimSpace(baseURL),
		model:   strings.TrimSpace(modelName),
	}
	if values.name == "" {
		return modelValues{}, fmt.Errorf("%w: name is required", ErrLLMInvalidInput)
	}
	if len([]rune(values.name)) > maxModelNameChars {
		return modelValues{}, fmt.Errorf("%w: name must be at most %d characters", ErrLLMInvalidInput, maxModelNameChars)
	}
	if values.baseURL == "" {
		return modelValues{}, fmt.Errorf("%w: base_url is required", ErrLLMInvalidInput)
	}
	if len(values.baseURL) > maxBaseURLChars {
		return modelValues{}, fmt.Errorf("%w: base_url must be at most %d characters", ErrLLMInvalidInput, maxBaseURLChars)
	}
	parsed, err := url.Parse(values.baseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return modelValues{}, fmt.Errorf("%w: base_url must be an HTTP(S) URL", ErrLLMInvalidInput)
	}
	if values.model == "" {
		return modelValues{}, fmt.Errorf("%w: model is required", ErrLLMInvalidInput)
	}
	if len([]rune(values.model)) > maxModelChars {
		return modelValues{}, fmt.Errorf("%w: model must be at most %d characters", ErrLLMInvalidInput, maxModelChars)
	}

	if reasoningEffort != nil {
		effort := llmmodel.ReasoningEffort(strings.ToLower(strings.TrimSpace(*reasoningEffort)))
		if effort != "" {
			if !effort.Valid() {
				return modelValues{}, fmt.Errorf("%w: reasoning_effort must be low, medium, or high", ErrLLMInvalidInput)
			}
			values.effort = sql.NullString{String: string(effort), Valid: true}
		}
	}

	if contextWindow != nil {
		if *contextWindow <= 0 || *contextWindow > maxContextWindow {
			return modelValues{}, fmt.Errorf("%w: context_window must be between 1 and %d", ErrLLMInvalidInput, maxContextWindow)
		}
		values.contextWindow = sql.NullInt64{Int64: int64(*contextWindow), Valid: true}
	}
	if timeoutSeconds != nil {
		if *timeoutSeconds <= 0 || *timeoutSeconds > maxTimeoutSeconds {
			return modelValues{}, fmt.Errorf("%w: timeout_seconds must be between 1 and %d", ErrLLMInvalidInput, maxTimeoutSeconds)
		}
		values.timeoutSeconds = sql.NullInt64{Int64: int64(*timeoutSeconds), Valid: true}
	}
	return values, nil
}

func scanModel(row interface{ Scan(...any) error }) (llmmodel.ClinicLLMModel, error) {
	var (
		model          llmmodel.ClinicLLMModel
		effort         sql.NullString
		contextWindow  sql.NullInt64
		timeoutSeconds sql.NullInt64
		lastCheckedAt  sql.NullTime
	)
	if err := row.Scan(
		&model.ID,
		&model.Name,
		&model.APIKey,
		&model.BaseURL,
		&model.Model,
		&effort,
		&contextWindow,
		&timeoutSeconds,
		&lastCheckedAt,
	); err != nil {
		return llmmodel.ClinicLLMModel{}, err
	}
	if effort.Valid {
		value := llmmodel.ReasoningEffort(effort.String)
		model.ReasoningEffort = &value
	}
	if contextWindow.Valid {
		value := int(contextWindow.Int64)
		model.ContextWindow = &value
	}
	if timeoutSeconds.Valid {
		value := int(timeoutSeconds.Int64)
		model.TimeoutSeconds = &value
	}
	if lastCheckedAt.Valid {
		value := lastCheckedAt.Time
		model.LastCheckedAt = &value
	}
	return model, nil
}

func isForeignKeyViolation(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "foreign key") || strings.Contains(message, "23503")
}
