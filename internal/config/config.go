// Package config loads and validates the gateway's startup configuration.
package config

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

// Config contains the HTTP settings, tenants, and upstream definitions.
type Config struct {
	Server    Server     `yaml:"server"`
	Tenants   []Tenant   `yaml:"tenants"`
	Providers []Provider `yaml:"providers"`
}

// Server configures the HTTP listener and its resource limits.
type Server struct {
	Addr            string        `yaml:"addr"`             // TCP listen address.
	ReadTimeout     time.Duration `yaml:"read_timeout"`     // Time allowed to read an entire request.
	IdleTimeout     time.Duration `yaml:"idle_timeout"`     // Time to wait for the next request on a keep-alive connection.
	MaxBodyBytes    int64         `yaml:"max_body_bytes"`   // Maximum size of an incoming request body.
	ShutdownTimeout time.Duration `yaml:"shutdown_timeout"` // Time allowed for in-flight requests to finish on shutdown.
}

// Tenant associates a virtual key with an ID and a set of allowed routes.
type Tenant struct {
	ID         string  `yaml:"id"`          // Identifier used in request logs.
	VirtualKey string  `yaml:"virtual_key"` // Resolved bearer credential.
	Routes     []Route `yaml:"routes"`      // Models this tenant can use.
}

// Route maps a client-facing model to an ordered list of provider names.
type Route struct {
	Model     string   `yaml:"model"`     // Model name accepted from the client.
	Providers []string `yaml:"providers"` // Candidate providers in order of preference.
}

// Provider describes an upstream endpoint and its model names.
type Provider struct {
	Name     string            `yaml:"name"`      // Identifier referenced by a route.
	Type     string            `yaml:"type"`      // Protocol used by the provider.
	BaseURL  string            `yaml:"base_url"`  // Upstream origin with an optional path prefix.
	Timeout  time.Duration     `yaml:"timeout"`   // Time allowed for a complete upstream request.
	Think    *bool             `yaml:"think"`     // Ollama thinking mode, or nil for the model default.
	ModelMap map[string]string `yaml:"model_map"` // Mapping from client-facing to upstream model names.
}

var (
	envReference = regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*)\}$`)
	virtualKey   = regexp.MustCompile(`^vk-[A-Za-z0-9_-]{1,253}$`)
)

// Load reads a single YAML document from path, applies defaults, and resolves
// virtual keys. Configuration errors leave credential values out of the result.
func Load(path string) (*Config, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open config: %w", err)
	}
	defer file.Close()
	return decode(file)
}

func decode(r io.Reader) (*Config, error) {
	cfg := Config{Server: Server{
		Addr:            "127.0.0.1:8080",
		ReadTimeout:     30 * time.Second,
		IdleTimeout:     120 * time.Second,
		MaxBodyBytes:    1 << 20,
		ShutdownTimeout: 10 * time.Second,
	}}
	decoder := yaml.NewDecoder(r)
	decoder.KnownFields(true)
	// YAML parser errors can contain scalar values from the source file.
	if err := decoder.Decode(&cfg); err != nil {
		return nil, errors.New("config must be valid YAML with recognized fields and field types")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, errors.New("config must contain exactly one YAML document")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) validate() error {
	_, port, err := net.SplitHostPort(c.Server.Addr)
	if err != nil {
		return errors.New("server.addr must be a host:port address")
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return errors.New("server.addr must specify a numeric port from 0 to 65535")
	}
	if c.Server.ReadTimeout <= 0 || c.Server.IdleTimeout <= 0 || c.Server.ShutdownTimeout <= 0 {
		return errors.New("server timeouts must be positive")
	}
	if c.Server.MaxBodyBytes <= 0 {
		return errors.New("server.max_body_bytes must be positive")
	}
	if len(c.Providers) == 0 || len(c.Tenants) == 0 {
		return errors.New("config requires at least one provider and one tenant")
	}

	providers := make(map[string]Provider, len(c.Providers))
	for i, upstream := range c.Providers {
		if _, exists := providers[upstream.Name]; exists || !validName(upstream.Name) {
			return fmt.Errorf("providers[%d].name must be valid and unique", i)
		}
		if upstream.Type != "ollama" {
			return fmt.Errorf("providers[%d].type must be ollama", i)
		}
		endpoint, err := url.Parse(upstream.BaseURL)
		if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") ||
			endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" ||
			endpoint.ForceQuery || strings.Contains(upstream.BaseURL, "#") {
			return fmt.Errorf("providers[%d].base_url must be an HTTP(S) URL without credentials, query, or fragment", i)
		}
		if upstream.Timeout <= 0 || len(upstream.ModelMap) == 0 {
			return fmt.Errorf("providers[%d] requires a positive timeout and at least one model mapping", i)
		}
		for logical, model := range upstream.ModelMap {
			if !validName(logical) || !validName(model) {
				return fmt.Errorf("providers[%d].model_map must contain valid model names", i)
			}
		}
		providers[upstream.Name] = upstream
	}

	ids := make(map[string]bool, len(c.Tenants))
	keys := make(map[string]bool, len(c.Tenants))
	for i := range c.Tenants {
		tenant := &c.Tenants[i]
		if ids[tenant.ID] || !validName(tenant.ID) {
			return fmt.Errorf("tenants[%d].id must be valid and unique", i)
		}
		ids[tenant.ID] = true
		if match := envReference.FindStringSubmatch(tenant.VirtualKey); match != nil {
			tenant.VirtualKey = os.Getenv(match[1])
			if tenant.VirtualKey == "" {
				return fmt.Errorf("tenants[%d].virtual_key requires environment variable %s", i, match[1])
			}
		}
		if !virtualKey.MatchString(tenant.VirtualKey) || keys[tenant.VirtualKey] {
			return fmt.Errorf("tenants[%d].virtual_key must be a unique vk- credential", i)
		}
		keys[tenant.VirtualKey] = true
		if len(tenant.Routes) == 0 {
			return fmt.Errorf("tenants[%d].routes must contain at least one route", i)
		}
		models := make(map[string]bool, len(tenant.Routes))
		for j, route := range tenant.Routes {
			if models[route.Model] || !validName(route.Model) {
				return fmt.Errorf("tenants[%d].routes[%d].model must be valid and unique within the tenant", i, j)
			}
			models[route.Model] = true
			if len(route.Providers) != 1 {
				return fmt.Errorf("tenants[%d].routes[%d] requires exactly one provider", i, j)
			}
			if providers[route.Providers[0]].ModelMap[route.Model] == "" {
				return fmt.Errorf("tenants[%d].routes[%d] requires an existing provider with a mapping for its model", i, j)
			}
		}
	}
	return nil
}

func validName(name string) bool {
	return name != "" && strings.IndexFunc(name, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) == -1
}
