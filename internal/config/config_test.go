package config

import (
	"strings"
	"testing"
	"time"
)

const example = `
tenants:
  - id: demo
    virtual_key: "${TEST_GATEWAY_VIRTUAL_KEY}"
    routes:
      - model: local
        providers: [ollama]
providers:
  - name: ollama
    type: ollama
    base_url: http://127.0.0.1:11434
    timeout: 2s
    think: false
    model_map:
      local: llama3.2:1b
`

func TestDecodeDefaultsAndVirtualKey(t *testing.T) {
	t.Setenv("TEST_GATEWAY_VIRTUAL_KEY", "vk-test-secret")
	cfg, err := decode(strings.NewReader(example))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Addr != "127.0.0.1:8080" || cfg.Server.MaxBodyBytes != 1<<20 {
		t.Errorf("unexpected server defaults: %+v", cfg.Server)
	}
	if cfg.Tenants[0].VirtualKey != "vk-test-secret" {
		t.Error("virtual key was not resolved")
	}
	if cfg.Providers[0].Timeout != 2*time.Second {
		t.Errorf("provider timeout = %s, want 2s", cfg.Providers[0].Timeout)
	}
	if think := cfg.Providers[0].Think; think == nil || *think {
		t.Error("explicit think: false was not decoded")
	}
}

func TestDecodeRejectsInvalidConfig(t *testing.T) {
	t.Setenv("TEST_GATEWAY_VIRTUAL_KEY", "vk-test-secret")
	t.Setenv("TEST_GATEWAY_UNSET_KEY", "")
	tests := []struct {
		name string
		yaml string
		want string
	}{
		{"missing secret", strings.Replace(example, "TEST_GATEWAY_VIRTUAL_KEY", "TEST_GATEWAY_UNSET_KEY", 1), "requires environment variable"},
		{"unknown field", example + "unknown_field: vk-test-secret\n", "recognized fields"},
		{"invalid scalar", strings.Replace(example, "timeout: 2s", "timeout: vk-test-secret", 1), "recognized fields"},
		{"multiple documents", example + "---\n{}\n", "exactly one YAML document"},
		{"missing provider", strings.Replace(example, "[ollama]", "[missing]", 1), "existing provider"},
		{"multiple providers", strings.Replace(example, "[ollama]", "[ollama, backup]", 1), "exactly one provider"},
		{"missing model mapping", strings.Replace(example, "local: llama3.2", "other: llama3.2", 1), "mapping for its model"},
		{"credential in URL", strings.Replace(example, "127.0.0.1", "vk-test-secret@127.0.0.1", 1), "without credentials"},
		{"invalid port", example + "server:\n  addr: ':99999'\n", "numeric port"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := decode(strings.NewReader(tt.yaml))
			if cfg != nil || err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected config rejection with %q, got %v", tt.want, err)
			}
			if strings.Contains(err.Error(), "vk-test-secret") {
				t.Error("configuration error exposed a secret")
			}
		})
	}
}
