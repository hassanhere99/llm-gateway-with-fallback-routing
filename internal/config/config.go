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
	"strconv"
	"strings"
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
	Models map[string][]Target `yaml:"models"`
	// Pricing is keyed by "provider/model" (see Config.PriceOf).
	Pricing map[string]Price `yaml:"pricing"`
	Breaker Breaker          `yaml:"breaker"`
	Ledger  Ledger           `yaml:"ledger"`
}

// Ledger configures the asynchronous usage-event writer.
type Ledger struct {
	// BatchSize is the number of events that triggers an immediate flush.
	BatchSize int `yaml:"batch_size"`
	// FlushInterval is the longest an event waits before being written.
	FlushInterval Duration `yaml:"flush_interval"`
	// Buffer is the channel capacity; events beyond it are dropped, never blocked on.
	Buffer int `yaml:"buffer"`
}

// Price is what a model costs in micro-USD (1e-6 USD) per 1M tokens. The YAML holds
// decimal USD per 1M tokens; it is converted once, at load, so all money math at
// runtime is integer.
type Price struct {
	Input  int64
	Output int64
}

// maxPriceMicro caps a price at 1,000,000 USD per 1M tokens, which keeps every product
// of a price and a plausible token count far from int64 overflow and catches typos.
const maxPriceMicro = 1_000_000 * 1_000_000

// UnmarshalYAML implements yaml.Unmarshaler. Prices are read from the scalar's text, never
// through a float, so "0.15" is exactly 150000 micro-USD.
func (p *Price) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: price must be a mapping like { input: 3.00, output: 15.00 }", node.Line)
	}
	var gotIn, gotOut bool
	for i := 0; i+1 < len(node.Content); i += 2 {
		k, v := node.Content[i], node.Content[i+1]
		if v.Kind != yaml.ScalarNode {
			return fmt.Errorf("line %d: price %s must be a number", v.Line, k.Value)
		}
		micro, err := ParseMicroUSD(v.Value)
		if err != nil {
			return fmt.Errorf("line %d: price %s: %w", v.Line, k.Value, err)
		}
		switch k.Value {
		case "input":
			p.Input, gotIn = micro, true
		case "output":
			p.Output, gotOut = micro, true
		default:
			return fmt.Errorf("line %d: unknown price field %q (want input or output)", k.Line, k.Value)
		}
	}
	if !gotIn || !gotOut {
		return fmt.Errorf("line %d: price needs both input and output", node.Line)
	}
	return nil
}

// ParseMicroUSD converts a non-negative decimal USD string with at most 6 fractional
// digits ("3", "0.15", "15.00") to micro-USD.
func ParseMicroUSD(s string) (int64, error) {
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" || len(whole) > 7 || len(frac) > 6 || !digits(whole) || !digits(frac) || (strings.Contains(s, ".") && frac == "") {
		return 0, fmt.Errorf("%q is not a non-negative decimal with at most 6 fractional digits", s)
	}
	w, _ := strconv.ParseInt(whole, 10, 64)
	var f int64
	if frac != "" {
		f, _ = strconv.ParseInt((frac + "000000")[:6], 10, 64)
	}
	micro := w*1_000_000 + f
	if micro > maxPriceMicro {
		return 0, fmt.Errorf("%q is above the maximum of 1000000 USD per 1M tokens", s)
	}
	return micro, nil
}

func digits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// PriceOf returns the price of a target; ok is false if none is configured (validation
// guarantees one for every target in Models).
func (c *Config) PriceOf(t Target) (Price, bool) {
	p, ok := c.Pricing[t.Provider+"/"+t.Model]
	return p, ok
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
		Ledger:  Ledger{BatchSize: 200, FlushInterval: Duration(time.Second), Buffer: 10000},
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
	if c.Ledger.BatchSize < 1 {
		errs = append(errs, errors.New("ledger.batch_size must be >= 1"))
	}
	if c.Ledger.FlushInterval <= 0 {
		errs = append(errs, errors.New("ledger.flush_interval must be > 0"))
	}
	if c.Ledger.Buffer < 1 {
		errs = append(errs, errors.New("ledger.buffer must be >= 1"))
	}
	errs = append(errs, c.validateProviders()...)
	errs = append(errs, c.validateModels()...)
	errs = append(errs, c.validatePricing()...)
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
		// Without a key these providers send an empty credential, so every call 401s and
		// the client sees a 502. Self-hosted OpenAI-compatible servers legitimately run
		// without one, hence the host check.
		if p.APIKeyEnv == "" && err == nil && (p.Type == TypeAnthropic || (p.Type == TypeOpenAI && u.Hostname() == "api.openai.com")) {
			errs = append(errs, fmt.Errorf("providers.%s.api_key_env is required for %s", name, p.BaseURL))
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

// validatePricing requires a price for every target, so cost accounting never silently
// treats an unpriced model as free. All missing entries are reported together.
func (c *Config) validatePricing() []error {
	missing := map[string]bool{}
	for _, targets := range c.Models {
		for _, t := range targets {
			if _, ok := c.PriceOf(t); !ok {
				missing[t.Provider+"/"+t.Model] = true
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	keys := make([]string, 0, len(missing))
	for k := range missing {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return []error{fmt.Errorf("pricing: no price for %s (add provider/model entries under pricing)", strings.Join(keys, ", "))}
}
