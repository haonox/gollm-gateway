package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/haonox/gollm-gateway/internal/config"
	"github.com/haonox/gollm-gateway/internal/provider"
	"github.com/haonox/gollm-gateway/internal/provider/ollama"
)

const validChat = `{"model":"local","messages":[{"role":"user","content":"private-prompt"}],"temperature":0,"top_p":0.8,"max_tokens":32}`

func testGateway(t *testing.T, upstream http.HandlerFunc, logOutput io.Writer, timeout time.Duration, maxBodyBytes int64) http.Handler {
	t.Helper()
	ollamaServer := httptest.NewServer(upstream)
	t.Cleanup(ollamaServer.Close)
	client, err := ollama.New(ollamaServer.URL+"/prefix/", timeout, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Server: config.Server{MaxBodyBytes: maxBodyBytes},
		Providers: []config.Provider{
			{Name: "ollama", ModelMap: map[string]string{"local": "llama3.2:1b", "other": "other:1b"}},
		},
		Tenants: []config.Tenant{
			{ID: "a", VirtualKey: "vk-test-secret", Routes: []config.Route{{Model: "local", Providers: []string{"ollama"}}}},
			{ID: "b", VirtualKey: "vk-other", Routes: []config.Route{{Model: "other", Providers: []string{"ollama"}}}},
		},
	}
	handler, err := New(&cfg, map[string]provider.Provider{"ollama": client}, slog.New(slog.NewJSONHandler(logOutput, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

func chatRequestForTest(key, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestChatThroughOllama(t *testing.T) {
	logs := new(bytes.Buffer)
	gateway := testGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/prefix/api/chat" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected upstream request: %s %s, authorization present: %t", r.Method, r.URL.Path, r.Header.Get("Authorization") != "")
		}
		var request struct {
			Model    string             `json:"model"`
			Messages []provider.Message `json:"messages"`
			Stream   *bool              `json:"stream"`
			Options  struct {
				Temperature *float64 `json:"temperature"`
				TopP        float64  `json:"top_p"`
				NumPredict  int      `json:"num_predict"`
			} `json:"options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode upstream request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.Model != "llama3.2:1b" || request.Stream == nil || *request.Stream ||
			request.Options.Temperature == nil || *request.Options.Temperature != 0 ||
			request.Options.TopP != 0.8 || request.Options.NumPredict != 32 ||
			len(request.Messages) != 1 || request.Messages[0] != (provider.Message{Role: "user", Content: "private-prompt"}) {
			t.Errorf("unexpected Ollama payload: %+v", request)
		}
		io.WriteString(w, `{"message":{"role":"assistant","content":"private-reply"},"done":true,"done_reason":"length","prompt_eval_count":9,"eval_count":3}`)
	}, logs, time.Second, 1024)

	w := httptest.NewRecorder()
	gateway.ServeHTTP(w, chatRequestForTest("vk-test-secret", validChat))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body)
	}
	var completion chatCompletion
	if err := json.Unmarshal(w.Body.Bytes(), &completion); err != nil {
		t.Fatal(err)
	}
	if completion.Model != "local" || completion.Object != "chat.completion" || completion.Created <= 0 ||
		!strings.HasPrefix(completion.ID, "chatcmpl-") || len(completion.Choices) != 1 ||
		completion.Choices[0].Message.Content != "private-reply" || completion.Choices[0].FinishReason != "length" ||
		completion.Usage == nil || *completion.Usage != (provider.Usage{InputTokens: 9, OutputTokens: 3, TotalTokens: 12}) {
		t.Errorf("unexpected completion: %+v", completion)
	}
	if id := w.Header().Get("X-Request-ID"); id == "" || !strings.Contains(logs.String(), id) {
		t.Error("request ID is missing from response or log")
	}
	for _, secret := range []string{"vk-test-secret", "private-prompt", "private-reply"} {
		if strings.Contains(logs.String(), secret) {
			t.Error("request log exposed sensitive data")
		}
	}
}

func TestChatRejectsInvalidRequestsBeforeCallingOllama(t *testing.T) {
	var calls atomic.Int32
	gateway := testGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}, io.Discard, time.Second, 256)
	for _, tt := range []struct {
		name   string
		key    string
		body   string
		status int
		code   string
	}{
		{"wrong key", "vk-wrong", validChat, 401, "invalid_virtual_key"},
		{"cross-tenant model", "vk-other", validChat, 404, "model_not_found"},
		{"stream", "vk-test-secret", `{"stream":true}`, 400, "unsupported_stream"},
		{"tool field", "vk-test-secret", `{"tools":[]}`, 400, "invalid_json"},
		{"multiple objects", "vk-test-secret", validChat + `{}`, 400, "invalid_json"},
		{"null text", "vk-test-secret", `{"model":"local","messages":[{"role":"user","content":null}]}`, 400, "invalid_parameters"},
		{"too large", "vk-test-secret", validChat + strings.Repeat(" ", 256), 413, "body_too_large"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := chatRequestForTest(tt.key, tt.body)
			req.ContentLength = -1 // Exercise the reader limit even without Content-Length.
			w := httptest.NewRecorder()
			gateway.ServeHTTP(w, req)
			var response errorResponse
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if w.Code != tt.status || response.Error.Code != tt.code || response.Error.RequestID != w.Header().Get("X-Request-ID") {
				t.Errorf("status = %d, body = %s", w.Code, w.Body)
			}
		})
	}
	if calls.Load() != 0 {
		t.Errorf("invalid requests reached Ollama %d times", calls.Load())
	}
}

func TestChatSanitizesUpstreamFailure(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		gateway := testGateway(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			io.WriteString(w, `{"error":"private-upstream-detail"}`)
		}, io.Discard, time.Second, 1024)
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, chatRequestForTest("vk-test-secret", validChat))
		if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "private-upstream-detail") {
			t.Errorf("upstream status %d produced gateway status %d, body = %s", status, w.Code, w.Body)
		}
	}
}

func TestChatPropagatesCancellationAndTimeout(t *testing.T) {
	for _, tt := range []struct {
		name    string
		timeout time.Duration
		cancel  bool
	}{
		{"client cancellation", 10 * time.Second, true},
		{"provider timeout", 200 * time.Millisecond, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			started := make(chan struct{})
			stopped := make(chan struct{})
			abort := make(chan struct{})
			defer close(abort)
			gateway := testGateway(t, func(_ http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				close(started)
				select {
				case <-r.Context().Done():
					close(stopped)
				case <-abort:
				}
			}, io.Discard, tt.timeout, 1024)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := httptest.NewRecorder()
			finished := make(chan struct{})
			go func() {
				gateway.ServeHTTP(w, chatRequestForTest("vk-test-secret", validChat).WithContext(ctx))
				close(finished)
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("Ollama did not receive the request")
			}
			if tt.cancel {
				cancel()
			}
			select {
			case <-stopped:
			case <-time.After(3 * time.Second):
				t.Fatal("Ollama request context remained active")
			}
			select {
			case <-finished:
			case <-time.After(3 * time.Second):
				t.Fatal("gateway handler did not return")
			}
			if !tt.cancel && w.Code != http.StatusGatewayTimeout {
				t.Errorf("timeout status = %d, want 504", w.Code)
			}
		})
	}
}
