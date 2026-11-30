// Package server exposes the gateway's HTTP endpoints.
package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/haonox/gollm-gateway/internal/config"
	"github.com/haonox/gollm-gateway/internal/provider"
)

const defaultMaxOutputTokens = 2048

type gateway struct {
	tenants      map[[sha256.Size]byte]tenant
	maxBodyBytes int64
	logger       *slog.Logger
}

type tenant struct {
	id     string
	routes map[string]route
}

type route struct {
	providerName string
	client       provider.Provider
	model        string
}

// New returns an HTTP handler for a validated configuration and the named
// provider clients it references. The handler is safe for concurrent use.
func New(cfg *config.Config, clients map[string]provider.Provider, logger *slog.Logger) (http.Handler, error) {
	g := &gateway{
		tenants:      make(map[[sha256.Size]byte]tenant, len(cfg.Tenants)),
		maxBodyBytes: cfg.Server.MaxBodyBytes,
		logger:       logger,
	}
	upstreams := make(map[string]config.Provider, len(cfg.Providers))
	for _, upstream := range cfg.Providers {
		upstreams[upstream.Name] = upstream
	}
	for _, entry := range cfg.Tenants {
		t := tenant{id: entry.ID, routes: make(map[string]route, len(entry.Routes))}
		for _, mapping := range entry.Routes {
			name := mapping.Providers[0]
			client := clients[name]
			if client == nil {
				return nil, fmt.Errorf("missing client for provider %q", name)
			}
			t.routes[mapping.Model] = route{providerName: name, client: client, model: upstreams[name].ModelMap[mapping.Model]}
		}
		g.tenants[sha256.Sum256([]byte(entry.VirtualKey))] = t
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", g.chat)
	mux.HandleFunc("GET /healthz", healthy)
	mux.HandleFunc("GET /readyz", healthy)
	return mux, nil
}

func healthy(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

type chatRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string  `json:"role"`
		Content *string `json:"content"`
	} `json:"messages"`
	Stream      bool     `json:"stream"`
	Temperature *float64 `json:"temperature"`
	TopP        *float64 `json:"top_p"`
	MaxTokens   *int     `json:"max_tokens"`
}

type chatCompletion struct {
	ID      string          `json:"id"`
	Object  string          `json:"object"`
	Created int64           `json:"created"`
	Model   string          `json:"model"`
	Choices []choice        `json:"choices"`
	Usage   *provider.Usage `json:"usage,omitempty"`
}

type choice struct {
	Index        int              `json:"index"`
	Message      provider.Message `json:"message"`
	FinishReason string           `json:"finish_reason"`
}

type errorResponse struct {
	Error apiError `json:"error"`
}

type apiError struct {
	Type      string `json:"type"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id,omitempty"`
}

func (g *gateway) chat(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var random [16]byte
	rand.Read(random[:])
	suffix := hex.EncodeToString(random[:])
	id := "req_" + suffix
	w.Header().Set("X-Request-ID", id)

	status := http.StatusInternalServerError
	var tenantID, model, providerName, errorCode string
	var usage *provider.Usage
	var writeErr error
	defer func() {
		fields := []any{
			"request_id", id, "tenant", tenantID, "model", model, "provider", providerName,
			"status", status, "latency_ms", time.Since(start).Milliseconds(),
			"error_code", errorCode, "client_cancelled", errors.Is(r.Context().Err(), context.Canceled),
			"write_failed", writeErr != nil,
		}
		if usage != nil {
			fields = append(fields, "input_tokens", usage.InputTokens, "output_tokens", usage.OutputTokens)
		}
		g.logger.Info("chat request completed", fields...)
	}()
	fail := func(httpStatus int, kind, code, message string) {
		status, errorCode = httpStatus, code
		writeErr = writeJSON(w, status, errorResponse{Error: apiError{Type: kind, Code: code, Message: message, RequestID: id}})
	}

	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	token = strings.TrimLeft(token, " ")
	t, ok := g.tenants[sha256.Sum256([]byte(token))]
	if !strings.EqualFold(scheme, "Bearer") || !ok || len(r.Header.Values("Authorization")) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		fail(http.StatusUnauthorized, "authentication_error", "invalid_virtual_key", "a valid virtual key is required")
		return
	}
	tenantID = t.id
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		fail(http.StatusUnsupportedMediaType, "invalid_request_error", "unsupported_media_type", "content type must be application/json")
		return
	}
	if r.ContentLength > g.maxBodyBytes {
		fail(http.StatusRequestEntityTooLarge, "invalid_request_error", "body_too_large", "request body exceeds size limit")
		return
	}
	var input chatRequest
	if err := decodeRequest(http.MaxBytesReader(w, r.Body, g.maxBodyBytes), &input); err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			fail(http.StatusRequestEntityTooLarge, "invalid_request_error", "body_too_large", "request body exceeds size limit")
		} else {
			fail(http.StatusBadRequest, "invalid_request_error", "invalid_json", "expected one JSON object with supported chat fields")
		}
		return
	}
	if input.Stream {
		fail(http.StatusBadRequest, "invalid_request_error", "unsupported_stream", "stream must be false")
		return
	}
	request, err := input.toProviderRequest()
	if err != nil {
		fail(http.StatusBadRequest, "invalid_request_error", "invalid_parameters", err.Error())
		return
	}
	destination, ok := t.routes[input.Model]
	if !ok {
		fail(http.StatusNotFound, "invalid_request_error", "model_not_found", "the model is unavailable for this tenant")
		return
	}
	model, providerName = input.Model, destination.providerName
	request.Model = destination.model
	response, err := destination.client.Chat(r.Context(), request)
	switch {
	case errors.Is(r.Context().Err(), context.Canceled):
		// The client has disconnected. This status is used only in logs.
		status, errorCode = 499, "client_cancelled"
		return
	case errors.Is(err, context.DeadlineExceeded):
		fail(http.StatusGatewayTimeout, "server_error", "upstream_timeout", "the upstream provider timed out")
		return
	case err != nil:
		fail(http.StatusBadGateway, "server_error", "upstream_error", "the upstream provider could not complete the request")
		return
	}

	usage = response.Usage
	status = http.StatusOK
	writeErr = writeJSON(w, status, chatCompletion{
		ID:      "chatcmpl-" + suffix,
		Object:  "chat.completion",
		Created: start.Unix(),
		Model:   model,
		Choices: []choice{{Message: provider.Message{Role: "assistant", Content: response.Content}, FinishReason: response.FinishReason}},
		Usage:   usage,
	})
}

func decodeRequest(body io.Reader, input *chatRequest) error {
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(input); err != nil {
		return err
	}
	var extra json.RawMessage
	err := decoder.Decode(&extra)
	if err == io.EOF {
		return nil
	}
	if err == nil {
		return errors.New("multiple JSON values")
	}
	return err
}

func (c chatRequest) toProviderRequest() (provider.ChatRequest, error) {
	if strings.TrimSpace(c.Model) == "" || len(c.Messages) == 0 {
		return provider.ChatRequest{}, errors.New("model and at least one message are required")
	}
	if c.Temperature != nil && (*c.Temperature < 0 || *c.Temperature > 2) {
		return provider.ChatRequest{}, errors.New("temperature must be between 0 and 2")
	}
	if c.TopP != nil && (*c.TopP < 0 || *c.TopP > 1) {
		return provider.ChatRequest{}, errors.New("top_p must be between 0 and 1")
	}
	maxTokens := defaultMaxOutputTokens
	if c.MaxTokens != nil {
		if *c.MaxTokens <= 0 {
			return provider.ChatRequest{}, errors.New("max_tokens must be positive")
		}
		maxTokens = *c.MaxTokens
	}
	messages := make([]provider.Message, 0, len(c.Messages))
	for _, message := range c.Messages {
		switch message.Role {
		case "system", "user", "assistant":
		default:
			return provider.ChatRequest{}, errors.New("message role must be system, user, or assistant")
		}
		if message.Content == nil {
			return provider.ChatRequest{}, errors.New("message content must be a string")
		}
		messages = append(messages, provider.Message{Role: message.Role, Content: *message.Content})
	}
	return provider.ChatRequest{Messages: messages, Temperature: c.Temperature, TopP: c.TopP, MaxTokens: maxTokens}, nil
}

func writeJSON(w http.ResponseWriter, status int, value any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(value)
}
