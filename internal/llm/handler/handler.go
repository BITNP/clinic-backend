package handler

import (
	"net/http"
	"time"

	"clinic-backend/internal/httpx"
	llmmodel "clinic-backend/internal/llm/model"
	llmservice "clinic-backend/internal/llm/service"

	"github.com/gin-gonic/gin"
)

// Handler serves the LLM model pool admin API.
type Handler struct {
	svc *llmservice.Manager
}

// NewHandler builds a model pool handler.
func NewHandler(svc *llmservice.Manager) *Handler {
	return &Handler{svc: svc}
}

type modelResponse struct {
	ID              uint                      `json:"id"`
	Name            string                    `json:"name"`
	BaseURL         string                    `json:"base_url"`
	Model           string                    `json:"model"`
	ReasoningEffort *llmmodel.ReasoningEffort `json:"reasoning_effort"`
	ContextWindow   *int                      `json:"context_window"`
	TimeoutSeconds  *int                      `json:"timeout_seconds"`
	LastCheckedAt   *time.Time                `json:"last_checked_at"`
	APIKeySet       bool                      `json:"api_key_set"`
	Health          llmservice.Health         `json:"health"`
}

type poolResponse struct {
	Models   []modelResponse         `json:"models"`
	Policies []llmservice.PolicyView `json:"policies"`
}

type createModelRequest struct {
	Name            string  `json:"name" binding:"required,max=128"`
	APIKey          string  `json:"api_key" binding:"required"`
	BaseURL         string  `json:"base_url" binding:"required,max=512"`
	Model           string  `json:"model" binding:"required,max=128"`
	ReasoningEffort *string `json:"reasoning_effort" binding:"omitempty,oneof=low medium high"`
	ContextWindow   *int    `json:"context_window" binding:"omitempty,gt=0"`
	TimeoutSeconds  *int    `json:"timeout_seconds" binding:"omitempty,gt=0"`
}

type updateModelRequest struct {
	Name            string  `json:"name" binding:"required,max=128"`
	APIKey          *string `json:"api_key" binding:"omitempty,max=4096"`
	BaseURL         string  `json:"base_url" binding:"required,max=512"`
	Model           string  `json:"model" binding:"required,max=128"`
	ReasoningEffort *string `json:"reasoning_effort" binding:"omitempty,oneof=low medium high"`
	ContextWindow   *int    `json:"context_window" binding:"omitempty,gt=0"`
	TimeoutSeconds  *int    `json:"timeout_seconds" binding:"omitempty,gt=0"`
}

type replacePolicyRequest struct {
	ModelIDs []uint `json:"model_ids"`
}

func newModelResponse(model llmmodel.ClinicLLMModel, health llmservice.Health) modelResponse {
	return modelResponse{
		ID:              model.ID,
		Name:            model.Name,
		BaseURL:         model.BaseURL,
		Model:           model.Model,
		ReasoningEffort: model.ReasoningEffort,
		ContextWindow:   model.ContextWindow,
		TimeoutSeconds:  model.TimeoutSeconds,
		LastCheckedAt:   model.LastCheckedAt,
		APIKeySet:       model.APIKey != "",
		Health:          health,
	}
}

// GetPool returns every configured model with its connectivity state and every
// consumer policy.
func (h *Handler) GetPool(c *gin.Context) {
	models, err := h.svc.ListModels()
	if err != nil {
		writeLLMError(c, err)
		return
	}
	policies, err := h.svc.Policies()
	if err != nil {
		writeLLMError(c, err)
		return
	}
	health := h.svc.HealthSnapshot()

	responses := make([]modelResponse, len(models))
	for i, model := range models {
		responses[i] = newModelResponse(model, health[model.ID])
	}
	c.JSON(http.StatusOK, poolResponse{Models: responses, Policies: policies})
}

// CreateModel stores a new model.
func (h *Handler) CreateModel(c *gin.Context) {
	var req createModelRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	model, err := h.svc.CreateModel(llmservice.CreateModelInput{
		Name:            req.Name,
		APIKey:          req.APIKey,
		BaseURL:         req.BaseURL,
		Model:           req.Model,
		ReasoningEffort: req.ReasoningEffort,
		ContextWindow:   req.ContextWindow,
		TimeoutSeconds:  req.TimeoutSeconds,
	})
	if err != nil {
		writeLLMError(c, err)
		return
	}
	c.JSON(http.StatusCreated, newModelResponse(model, h.svc.HealthOf(model.ID)))
}

// UpdateModel replaces the editable fields of a model.
func (h *Handler) UpdateModel(c *gin.Context) {
	id, ok := httpx.ParseID(c)
	if !ok {
		return
	}

	var req updateModelRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	model, err := h.svc.UpdateModel(id, llmservice.UpdateModelInput{
		Name:            req.Name,
		APIKey:          req.APIKey,
		BaseURL:         req.BaseURL,
		Model:           req.Model,
		ReasoningEffort: req.ReasoningEffort,
		ContextWindow:   req.ContextWindow,
		TimeoutSeconds:  req.TimeoutSeconds,
	})
	if err != nil {
		writeLLMError(c, err)
		return
	}
	c.JSON(http.StatusOK, newModelResponse(model, h.svc.HealthOf(model.ID)))
}

// DeleteModel removes a model that no policy references.
func (h *Handler) DeleteModel(c *gin.Context) {
	id, ok := httpx.ParseID(c)
	if !ok {
		return
	}
	if err := h.svc.DeleteModel(id); err != nil {
		writeLLMError(c, err)
		return
	}
	c.JSON(http.StatusNoContent, nil)
}

// CheckModel probes one model now and returns its connectivity.
func (h *Handler) CheckModel(c *gin.Context) {
	id, ok := httpx.ParseID(c)
	if !ok {
		return
	}
	health, err := h.svc.CheckModel(c.Request.Context(), id)
	if err != nil {
		writeLLMError(c, err)
		return
	}
	c.JSON(http.StatusOK, health)
}

// ReplacePolicy stores the ordered model policy of a consumer.
func (h *Handler) ReplacePolicy(c *gin.Context) {
	var req replacePolicyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if err := h.svc.ReplacePolicy(c.Param("consumer"), req.ModelIDs); err != nil {
		writeLLMError(c, err)
		return
	}
	policies, err := h.svc.Policies()
	if err != nil {
		writeLLMError(c, err)
		return
	}
	for _, policy := range policies {
		if policy.Consumer == c.Param("consumer") {
			c.JSON(http.StatusOK, policy)
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"consumer": c.Param("consumer"), "model_ids": []uint{}})
}

var llmErrorMappings = []httpx.ErrStatus{
	{Err: llmservice.ErrLLMInvalidInput, Status: http.StatusBadRequest},
	{Err: llmservice.ErrConsumerUnknown, Status: http.StatusNotFound},
	{Err: llmservice.ErrModelNotFound, Status: http.StatusNotFound},
	{Err: llmservice.ErrModelNameTaken, Status: http.StatusConflict},
	{Err: llmservice.ErrModelInUse, Status: http.StatusConflict},
}

func writeLLMError(c *gin.Context, err error) {
	httpx.WriteMappedError(c, err, llmErrorMappings)
}
