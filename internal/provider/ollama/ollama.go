// Package ollama adapts the native Ollama chat API to the gateway's provider contract.
package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"time"

	"github.com/haonox/gollm-gateway/internal/provider"
)

const maxResponseBytes = 4 << 20

// Client sends chat requests to an Ollama endpoint. It is safe for concurrent use.
type Client struct {
	endpoint string
	client   *http.Client
	think    *bool
}

// New returns an Ollama client for a validated base URL and positive timeout.
// The timeout covers reading the response body. A nil think uses the model
// default. Otherwise, New copies the value to use for all requests.
func New(baseURL string, timeout time.Duration, think *bool) (*Client, error) {
	endpoint, err := url.JoinPath(baseURL, "api/chat")
	if err != nil {
		return nil, errors.New("invalid Ollama base URL")
	}
	if think != nil {
		think = new(*think)
	}
	return &Client{
		endpoint: endpoint,
		think:    think,
		client: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

type chatRequest struct {
	Model    string             `json:"model"`
	Messages []provider.Message `json:"messages"`
	Stream   bool               `json:"stream"`
	Think    *bool              `json:"think,omitempty"`
	Options  chatOptions        `json:"options"`
}

type chatOptions struct {
	Temperature *float64 `json:"temperature,omitempty"`
	TopP        *float64 `json:"top_p,omitempty"`
	NumPredict  int      `json:"num_predict"`
}

type chatResponse struct {
	Message struct {
		Role    string  `json:"role"`
		Content *string `json:"content"`
	} `json:"message"`
	Done            bool   `json:"done"`
	DoneReason      string `json:"done_reason"`
	PromptEvalCount *int64 `json:"prompt_eval_count"`
	EvalCount       *int64 `json:"eval_count"`
}

// Chat returns Ollama's completed reply for request. It stops the upstream call
// when ctx is canceled or the configured client timeout elapses.
func (c *Client) Chat(ctx context.Context, request provider.ChatRequest) (provider.ChatResponse, error) {
	payload, err := json.Marshal(chatRequest{
		Model:    request.Model,
		Messages: request.Messages,
		Think:    c.think,
		Options: chatOptions{
			Temperature: request.Temperature,
			TopP:        request.TopP,
			NumPredict:  request.MaxTokens,
		},
	})
	if err != nil {
		return provider.ChatResponse{}, fmt.Errorf("encode Ollama request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return provider.ChatResponse{}, fmt.Errorf("create Ollama request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return provider.ChatResponse{}, fmt.Errorf("call Ollama: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return provider.ChatResponse{}, fmt.Errorf("Ollama returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return provider.ChatResponse{}, fmt.Errorf("read Ollama response: %w", err)
	}
	if len(body) > maxResponseBytes {
		return provider.ChatResponse{}, errors.New("Ollama response exceeds size limit")
	}
	var result chatResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return provider.ChatResponse{}, errors.New("Ollama returned invalid JSON")
	}
	if !result.Done || result.Message.Role != "assistant" || result.Message.Content == nil {
		return provider.ChatResponse{}, errors.New("Ollama returned an incomplete chat response")
	}
	reason := result.DoneReason
	switch reason {
	case "":
		reason = "stop"
	case "stop", "length":
	default:
		return provider.ChatResponse{}, errors.New("Ollama returned an unsupported finish reason")
	}
	response := provider.ChatResponse{Content: *result.Message.Content, FinishReason: reason}
	if result.PromptEvalCount != nil && result.EvalCount != nil {
		input, output := *result.PromptEvalCount, *result.EvalCount
		if input < 0 || output < 0 || input > math.MaxInt64-output {
			return provider.ChatResponse{}, errors.New("Ollama returned invalid token usage")
		}
		response.Usage = &provider.Usage{InputTokens: input, OutputTokens: output, TotalTokens: input + output}
	}
	return response, nil
}
