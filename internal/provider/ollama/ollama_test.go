package ollama

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/haonox/gollm-gateway/internal/provider"
)

func TestChatSendsConfiguredThinkingMode(t *testing.T) {
	for _, tt := range []struct {
		name  string
		think *bool
		want  string
	}{
		{"model default", nil, ""},
		{"disabled", new(false), "false"},
		{"enabled", new(true), "true"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decode upstream request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if got := string(request["think"]); got != tt.want {
					t.Errorf("upstream think = %q, want %q", got, tt.want)
				}
				io.WriteString(w, `{"message":{"role":"assistant","content":"hello"},"done":true}`)
			}))
			defer upstream.Close()

			client, err := New(upstream.URL, time.Second, tt.think)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Chat(t.Context(), provider.ChatRequest{
				Model:     "qwen3:0.6b",
				Messages:  []provider.Message{{Role: "user", Content: "hello"}},
				MaxTokens: 64,
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
