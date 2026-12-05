// Package config loads and validates the gateway's YAML configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"time"

	"go.yaml.in/yaml/v3"
)

// Duration is a time.Duration that unmarshals from strings like "120s".
type Duration time.Duration

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var s string
	if err := node.Decode(&s); err != nil {
		return fmt.Errorf("duration must be a string like \"30s\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

// Std returns the value as a time.Duration.
func (d Duration) Std() time.Duration { return time.Duration(d) }

// Provider types accepted in providers.<name>.type.
const (
	TypeOpenAI    = "openai"
	TypeAnthropic = "anthropic"
)

// Config is the root of config.yaml. New sections (pricing, breaker, ...) are added as
// sibling fields in later phases.
type Config struct {
	Server    Server              `yaml:"server"`
	Providers map[string]Provider `yaml:"providers"`
	// Models maps a client-facing alias to its ordered list of upstream targets.
	Models  map[string][]Target `yaml:"models"`
	Breaker Breaker             `yaml:"breaker"`
}

// DefaultFirstByteTimeout applies to targets that do not set first_byte_timeout.
const DefaultFirstByteTimeout = 30 * time.Second

// Breaker configures the per-provider circuit breaker.
type Breaker struct {
	// FailureThreshold is the number of consecutive provider failures that opens the circuit.
	FailureThreshold int `yaml:"failure_threshold"`
	// Cooldown is how long an open circuit rejects before letting one probe through.
	Cooldown Duration `yaml:"cooldown"`
}

// Provider is one upstream API. The key itself never lives in the file: APIKeyEnv names
// the environment variable that holds it.
type Provider struct {
	Type      string `yaml:"type"`
	BaseURL   string `yaml:"base_url"`
	APIKeyEnv string `yaml:"api_key_env"`
}

// APIKey returns the key from the environment ("" when api_key_env is unset).
func (p Provider) APIKey() string {
	if p.APIKeyEnv == "" {
		return ""
	}
	return os.Getenv(p.APIKeyEnv)
}

// Target is one provider/model pair an alias can be served from.
type Target struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
	// FirstByteTimeout bounds the wait for the first byte (whole response when not
	// streaming, first chunk when streaming). Unset or 0 becomes DefaultFirstByteTimeout.
	FirstByteTimeout Duration `yaml:"first_byte_timeout"`
}

// Aliases returns the configured model aliases, sorted.
func (c *Config) Aliases() []string {
	out := make([]string, 0, len(c.Models))
	for a := range c.Models {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// Server configures the HTTP listeners and lifecycle.
type Server struct {
	Addr            string   `yaml:"addr"`
	MetricsAddr     string   `yaml:"metrics_addr"`
	MaxBodyBytes    int64    `yaml:"max_body_bytes"`
	RequestTimeout  Duration `yaml:"request_timeout"`
	ShutdownTimeout Duration `yaml:"shutdown_timeout"`
}

func defaults() Config {
	return Config{
		Server: Server{
			Addr:            ":8080",
			MetricsAddr:     ":9090",
			MaxBodyBytes:    1 << 20,
			RequestTimeout:  Duration(120 * time.Second),
			ShutdownTimeout: Duration(20 * time.Second),
		},
		Breaker: Breaker{FailureThreshold: 5, Cooldown: Duration(30 * time.Second)},
	}
}

// Load reads, parses and validates the config file at path. Unknown fields are errors so
// that typos do not silently fall back to defaults.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}
	cfg := defaults()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	// io.EOF means an empty file, which is valid: everything defaults.
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	for _, targets := range cfg.Models {
		for i := range targets {
			if targets[i].FirstByteTimeout == 0 {
				targets[i].FirstByteTimeout = Duration(DefaultFirstByteTimeout)
			}
		}
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("invalid config %s: %w", path, err)
	}
	return &cfg, nil
}

func (c *Config) validate() error {
	var errs []error
	s := c.Server
	if s.Addr == "" {
		errs = append(errs, errors.New("server.addr must not be empty"))
	}
	if s.MetricsAddr == "" {
		errs = append(errs, errors.New("server.metrics_addr must not be empty"))
	}
	if s.MaxBodyBytes <= 0 {
		errs = append(errs, errors.New("server.max_body_bytes must be > 0"))
	}
	if s.RequestTimeout <= 0 {
		errs = append(errs, errors.New("server.request_timeout must be > 0"))
	}
	if s.ShutdownTimeout <= 0 {
		errs = append(errs, errors.New("server.shutdown_timeout must be > 0"))
	}
	if c.Breaker.FailureThreshold < 1 {
		errs = append(errs, errors.New("breaker.failure_threshold must be >= 1"))
	}
	if c.Breaker.Cooldown <= 0 {
		errs = append(errs, errors.New("breaker.cooldown must be > 0"))
	}
	errs = append(errs, c.validateProviders()...)
	errs = append(errs, c.validateModels()...)
	return errors.Join(errs...)
}

func (c *Config) validateProviders() []error {
	var errs []error
	names := make([]string, 0, len(c.Providers))
	for n := range c.Providers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		p := c.Providers[name]
		switch p.Type {
		case TypeOpenAI, TypeAnthropic:
		default:
			errs = append(errs, fmt.Errorf("providers.%s.type %q is unknown (want %s or %s)", name, p.Type, TypeOpenAI, TypeAnthropic))
		}
		u, err := url.Parse(p.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("providers.%s.base_url %q must be an http(s) URL", name, p.BaseURL))
		}
		if p.APIKeyEnv != "" && os.Getenv(p.APIKeyEnv) == "" {
			errs = append(errs, fmt.Errorf("providers.%s.api_key_env: environment variable %s is empty or unset", name, p.APIKeyEnv))
		}
	}
	return errs
}

func (c *Config) validateModels() []error {
	var errs []error
	for _, alias := range c.Aliases() {
		targets := c.Models[alias]
		if alias == "" {
			errs = append(errs, errors.New("models: alias must not be empty"))
		}
		if len(targets) == 0 {
			errs = append(errs, fmt.Errorf("models.%s must have at least one target", alias))
		}
		for i, t := range targets {
			if _, ok := c.Providers[t.Provider]; !ok {
				errs = append(errs, fmt.Errorf("models.%s[%d].provider %q is not defined under providers", alias, i, t.Provider))
			}
			if t.Model == "" {
				errs = append(errs, fmt.Errorf("models.%s[%d].model must not be empty", alias, i))
			}
			if t.FirstByteTimeout <= 0 {
				errs = append(errs, fmt.Errorf("models.%s[%d].first_byte_timeout must be > 0", alias, i))
			}
		}
	}
	return errs
}
