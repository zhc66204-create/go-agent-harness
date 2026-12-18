package llm

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"time"
)

type Message struct {
	Role             string     `json:"role"`
	Content          string     `json:"content,omitempty"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
	Name             string     `json:"name,omitempty"`
}

// SanitizeMessagesForModel prepares conversation history for cross-model hot-swapping.
// Non-reasoning models may reject or mishandle reasoning_content, so we strip it when
// routing to a non-reasoner model while preserving it for reasoning models.
func SanitizeMessagesForModel(model string, msgs []Message) []Message {
	isReasoner := IsReasoningModel(model)
	out := make([]Message, len(msgs))
	for i, m := range msgs {
		if !isReasoner {
			m.ReasoningContent = ""
		}
		out[i] = m
	}
	return out
}

// IsReasoningModel reports whether a model ID is a reasoning/thinking model.
func IsReasoningModel(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "reasoner") ||
		strings.Contains(m, "r1") ||
		strings.HasPrefix(m, "o1") ||
		strings.HasPrefix(m, "o3") ||
		strings.HasPrefix(m, "o4")
}

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ToolDef struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

type FunctionDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type Usage struct {
	PromptTokens          int `json:"prompt_tokens"`
	CompletionTokens      int `json:"completion_tokens"`
	TotalTokens           int `json:"total_tokens"`
	PromptCacheHitTokens  int `json:"prompt_cache_hit_tokens,omitempty"`  // DeepSeek native field
	PromptCacheMissTokens int `json:"prompt_cache_miss_tokens,omitempty"` // DeepSeek native field
	PromptTokensDetails   *struct {
		CachedTokens int `json:"cached_tokens,omitempty"` // OpenAI native field
	} `json:"prompt_tokens_details,omitempty"`
}

// EffectiveCacheHitTokens normalizes cache hit tokens across DeepSeek and OpenAI schemas.
func (u Usage) EffectiveCacheHitTokens() int {
	if u.PromptCacheHitTokens > 0 {
		return u.PromptCacheHitTokens
	}
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		return u.PromptTokensDetails.CachedTokens
	}
	return 0
}

// EffectiveCacheMissTokens returns non-cached prompt tokens.
func (u Usage) EffectiveCacheMissTokens() int {
	if u.PromptCacheMissTokens > 0 {
		return u.PromptCacheMissTokens
	}
	miss := u.PromptTokens - u.EffectiveCacheHitTokens()
	if miss < 0 {
		return 0
	}
	return miss
}

// EstimateCostUSD estimates API cost in USD from token usage (default rates tuned for deepseek-chat).
func EstimateCostUSD(model string, promptHit, promptMiss, completion int) float64 {
	// Default: DeepSeek V3 / deepseek-chat ($0.07/1M cache hit, $0.27/1M cache miss, $1.10/1M output)
	hitRate := 0.07
	missRate := 0.27
	outRate := 1.10

	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "deepseek-reasoner"):
		hitRate, missRate, outRate = 0.14, 0.55, 2.19
	case strings.Contains(m, "gpt-4o-mini"):
		hitRate, missRate, outRate = 0.075, 0.15, 0.60
	case strings.Contains(m, "gpt-4o"):
		hitRate, missRate, outRate = 1.25, 2.50, 10.00
	case strings.Contains(m, "claude-3-5-sonnet"), strings.Contains(m, "claude-sonnet"):
		hitRate, missRate, outRate = 0.30, 3.00, 15.00
	}

	cost := (float64(promptHit)*hitRate + float64(promptMiss)*missRate + float64(completion)*outRate) / 1_000_000.0
	return math.Round(cost*100000) / 100000
}

type ChatRequest struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	Tools       []ToolDef `json:"tools,omitempty"`
	Temperature float64   `json:"temperature"`
}

type ChatResponse struct {
	Choices []struct {
		Message      Message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
	Usage Usage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type Client interface {
	Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error)
}

type OpenAICompatClient struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
	MaxRetries int
}

func NewOpenAICompatClient(baseURL, apiKey string) *OpenAICompatClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if os.Getenv("HARNESS_TLS_INSECURE") == "1" {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &OpenAICompatClient{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		HTTPClient: &http.Client{
			Timeout:   180 * time.Second,
			Transport: transport,
		},
		MaxRetries: 3,
	}
}

func (c *OpenAICompatClient) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal chat request: %w", err)
	}

	retries := c.MaxRetries
	if retries < 0 {
		retries = 0
	}

	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(1<<uint(attempt-1)) * time.Second
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
		}

		parsed, retryable, err := c.doOnce(ctx, body)
		if err == nil {
			return parsed, nil
		}
		lastErr = err
		if !retryable || ctx.Err() != nil {
			return nil, lastErr
		}
	}
	return nil, lastErr
}

func (c *OpenAICompatClient) doOnce(ctx context.Context, body []byte) (*ChatResponse, bool, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, false, fmt.Errorf("build http request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}

	resp, err := c.HTTPClient.Do(httpReq)
	if err != nil {
		// Retry transient network errors (EOF, connection reset) unless parent ctx expired.
		return nil, ctx.Err() == nil, fmt.Errorf("llm http call: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, ctx.Err() == nil, fmt.Errorf("read llm response: %w", err)
	}

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, true, fmt.Errorf("llm api transient error (status=%d): %s", resp.StatusCode, string(raw))
	}

	var parsed ChatResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, false, fmt.Errorf("unmarshal llm response (status=%d): %w; body=%s", resp.StatusCode, err, string(raw))
	}
	if resp.StatusCode >= 400 || parsed.Error != nil {
		msg := string(raw)
		if parsed.Error != nil {
			msg = parsed.Error.Message
		}
		return nil, false, fmt.Errorf("llm api error (status=%d): %s", resp.StatusCode, msg)
	}
	if len(parsed.Choices) == 0 {
		return nil, false, fmt.Errorf("llm returned empty choices")
	}
	return &parsed, false, nil
}
