// Package provider defines the protocol-independent chat contract.
package provider

import "context"

// Provider completes non-streaming chat requests. Implementations are safe for
// concurrent use and honor cancellation of the supplied context.
type Provider interface {
	Chat(ctx context.Context, request ChatRequest) (ChatResponse, error)
}

// ChatRequest is a text conversation using the provider's physical model name.
type ChatRequest struct {
	Model       string    // Upstream model name.
	Messages    []Message // Conversation in input order.
	Temperature *float64  // Sampling temperature, or nil for the provider default.
	TopP        *float64  // Nucleus sampling threshold, or nil for the provider default.
	MaxTokens   int       // Maximum number of generated tokens.
}

// Message is a text turn with its speaker role and content.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ChatResponse holds one completed assistant reply and its reported usage.
type ChatResponse struct {
	Content      string // Text returned by the assistant.
	FinishReason string // Reason generation ended, expressed in client-facing terms.
	Usage        *Usage // Token counts, or nil when the provider omitted them.
}

// Usage holds the provider-reported input, output, and total token counts.
type Usage struct {
	InputTokens  int64 `json:"prompt_tokens"`
	OutputTokens int64 `json:"completion_tokens"`
	TotalTokens  int64 `json:"total_tokens"`
}
