package agent

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	einoopenai "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// maxIdleConnsPerHost keeps one warm connection per slot model.
const maxIdleConnsPerHost = 2

// ChatModelConfig describes one OpenAI-compatible Eino chat model.
type ChatModelConfig struct {
	APIKey  string
	BaseURL string
	Model   string
	// ReasoningEffort is "low", "medium", "high", or empty to use the
	// provider default.
	ReasoningEffort string
	Timeout         time.Duration
}

func (c ChatModelConfig) validate() error {
	if strings.TrimSpace(c.APIKey) == "" {
		return fmt.Errorf("agent: model API key is required")
	}
	if strings.TrimSpace(c.BaseURL) == "" {
		return fmt.Errorf("agent: model base URL is required")
	}
	if strings.TrimSpace(c.Model) == "" {
		return fmt.Errorf("agent: model name is required")
	}
	if c.Timeout < 0 {
		return fmt.Errorf("agent: model timeout must not be negative")
	}
	if _, err := c.reasoningEffortLevel(); err != nil {
		return err
	}
	return nil
}

// reasoningEffortLevel maps the configuration value onto the Eino level. An
// empty value keeps the provider default and is omitted from the request.
func (c ChatModelConfig) reasoningEffortLevel() (einoopenai.ReasoningEffortLevel, error) {
	switch strings.ToLower(strings.TrimSpace(c.ReasoningEffort)) {
	case "":
		return "", nil
	case "low":
		return einoopenai.ReasoningEffortLevelLow, nil
	case "medium":
		return einoopenai.ReasoningEffortLevelMedium, nil
	case "high":
		return einoopenai.ReasoningEffortLevelHigh, nil
	default:
		return "", fmt.Errorf("agent: model reasoning effort must be low, medium, or high")
	}
}

// NewChatModel builds one Eino OpenAI-compatible chat model with a dedicated
// HTTP client. Each pool slot owns one model so requests never share a
// conversation or a connection pool.
func NewChatModel(ctx context.Context, cfg ChatModelConfig) (model.BaseChatModel, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	reasoningEffort, err := cfg.reasoningEffortLevel()
	if err != nil {
		return nil, err
	}

	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		transport = &http.Transport{}
	} else {
		transport = transport.Clone()
	}
	transport.MaxIdleConns = maxIdleConnsPerHost
	transport.MaxIdleConnsPerHost = maxIdleConnsPerHost

	client := &http.Client{Transport: transport}
	if cfg.Timeout > 0 {
		client.Timeout = cfg.Timeout
	}

	chat, err := einoopenai.NewChatModel(ctx, &einoopenai.ChatModelConfig{
		APIKey:          strings.TrimSpace(cfg.APIKey),
		BaseURL:         strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		Model:           strings.TrimSpace(cfg.Model),
		ReasoningEffort: reasoningEffort,
		HTTPClient:      client,
		ResponseFormat: &einoopenai.ChatCompletionResponseFormat{
			Type: einoopenai.ChatCompletionResponseFormatTypeJSONObject,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("agent: create chat model: %w", err)
	}
	return chat, nil
}

// CheckConnection verifies that the configured provider accepts a minimal chat
// completion. It builds a dedicated model so the check never touches tagger
// sessions.
func CheckConnection(ctx context.Context, cfg ChatModelConfig) error {
	chat, err := NewChatModel(ctx, cfg)
	if err != nil {
		return err
	}

	resp, err := chat.Generate(ctx,
		[]*schema.Message{schema.UserMessage(`Reply with this JSON object: {"ok":true}`)},
		model.WithTemperature(0),
		model.WithMaxTokens(16),
	)
	if err != nil {
		return fmt.Errorf("agent: model provider request: %w", err)
	}
	if resp == nil {
		return fmt.Errorf("agent: model provider returned no message")
	}
	return nil
}

// ChatModelFactory creates one chat model. The pool calls it once per slot.
type ChatModelFactory func() (model.BaseChatModel, error)

// NewChatModelFactory returns a factory that builds models from cfg.
func NewChatModelFactory(ctx context.Context, cfg ChatModelConfig) ChatModelFactory {
	return func() (model.BaseChatModel, error) {
		return NewChatModel(ctx, cfg)
	}
}
