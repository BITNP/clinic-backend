package model

import "time"

const (
	// DefaultContextWindow is the session context budget used when a model
	// leaves context_window unset.
	DefaultContextWindow = 32000
	// DefaultTimeout bounds one request to a model that leaves timeout_seconds
	// unset.
	DefaultTimeout = 30 * time.Second
)

// ReasoningEffort is the provider reasoning level requested from a model.
type ReasoningEffort string

const (
	ReasoningEffortLow    ReasoningEffort = "low"
	ReasoningEffortMedium ReasoningEffort = "medium"
	ReasoningEffortHigh   ReasoningEffort = "high"
)

// Valid reports whether the reasoning effort level is supported.
func (e ReasoningEffort) Valid() bool {
	switch e {
	case ReasoningEffortLow, ReasoningEffortMedium, ReasoningEffortHigh:
		return true
	default:
		return false
	}
}

// ClinicLLMModel is one configured OpenAI-compatible chat model. The API key
// is never serialized.
type ClinicLLMModel struct {
	ID              uint             `gorm:"primaryKey;autoIncrement;column:id" json:"id"`
	Name            string           `gorm:"size:128;not null;uniqueIndex;column:name" json:"name"`
	APIKey          string           `gorm:"type:text;not null;default:'';column:api_key" json:"-"`
	BaseURL         string           `gorm:"size:512;not null;column:base_url" json:"base_url"`
	Model           string           `gorm:"size:128;not null;column:model" json:"model"`
	ReasoningEffort *ReasoningEffort `gorm:"type:varchar(16);column:reasoning_effort" json:"reasoning_effort"`
	ContextWindow   *int             `gorm:"column:context_window" json:"context_window"`
	TimeoutSeconds  *int             `gorm:"column:timeout_seconds" json:"timeout_seconds"`
	// LastCheckedAt is the persisted time of the last connectivity check. It
	// survives restarts; the verdict itself is process-local.
	LastCheckedAt *time.Time `gorm:"column:last_checked_at" json:"last_checked_at"`
}

// TableName overrides GORM's default pluralized table name.
func (ClinicLLMModel) TableName() string {
	return "clinic_llm_model"
}

// EffectiveContextWindow returns the stored context budget or the default.
func (m ClinicLLMModel) EffectiveContextWindow() int {
	if m.ContextWindow != nil && *m.ContextWindow > 0 {
		return *m.ContextWindow
	}
	return DefaultContextWindow
}

// EffectiveTimeout returns the stored request timeout or the default.
func (m ClinicLLMModel) EffectiveTimeout() time.Duration {
	if m.TimeoutSeconds != nil && *m.TimeoutSeconds > 0 {
		return time.Duration(*m.TimeoutSeconds) * time.Second
	}
	return DefaultTimeout
}

// ClinicLLMPolicyItem places one model in a consumer's ordered policy. The
// first model in order is the preferred model.
type ClinicLLMPolicyItem struct {
	ID       uint            `gorm:"primaryKey;autoIncrement;column:id"`
	Consumer string          `gorm:"size:32;not null;uniqueIndex:idx_llm_policy_model,priority:1;uniqueIndex:idx_llm_policy_position,priority:1;column:consumer"`
	ModelID  uint            `gorm:"not null;uniqueIndex:idx_llm_policy_model,priority:2;column:model_id"`
	Position int             `gorm:"not null;uniqueIndex:idx_llm_policy_position,priority:2;column:position"`
	Model    *ClinicLLMModel `gorm:"foreignKey:ModelID;constraint:OnDelete:RESTRICT"`
}

// TableName overrides GORM's default pluralized table name.
func (ClinicLLMPolicyItem) TableName() string {
	return "clinic_llm_policy_item"
}
