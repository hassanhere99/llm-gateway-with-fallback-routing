package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const validProviders = "providers:\n  fake: { type: openai, base_url: \"http://fakeprovider:8081/v1\" }\n"

func TestLoad(t *testing.T) {
	t.Setenv("TEST_GW_KEY", "secret")
	t.Setenv("TEST_GW_UNSET", "")
	tests := []struct {
		name    string
		yaml    string
		wantErr string
		check   func(t *testing.T, c *Config)
	}{
		{
			name: "empty file uses defaults",
			yaml: "",
			check: func(t *testing.T, c *Config) {
				s := c.Server
				if s.Addr != ":8080" || s.MetricsAddr != ":9090" || s.MaxBodyBytes != 1<<20 ||
					s.RequestTimeout.Std() != 120*time.Second || s.ShutdownTimeout.Std() != 20*time.Second {
					t.Fatalf("unexpected defaults: %+v", s)
				}
			},
		},
		{
			name: "overrides and partial section",
			yaml: "server:\n  addr: \":9000\"\n  request_timeout: 1m30s\n",
			check: func(t *testing.T, c *Config) {
				if c.Server.Addr != ":9000" {
					t.Fatalf("addr = %q", c.Server.Addr)
				}
				if c.Server.RequestTimeout.Std() != 90*time.Second {
					t.Fatalf("request_timeout = %v", c.Server.RequestTimeout.Std())
				}
				if c.Server.MetricsAddr != ":9090" {
					t.Fatalf("metrics_addr default lost: %q", c.Server.MetricsAddr)
				}
			},
		},
		{
			name: "breaker defaults",
			yaml: "",
			check: func(t *testing.T, c *Config) {
				if c.Breaker.FailureThreshold != 5 || c.Breaker.Cooldown.Std() != 30*time.Second {
					t.Fatalf("breaker = %+v", c.Breaker)
				}
			},
		},
		{
			name: "breaker override",
			yaml: "breaker:\n  failure_threshold: 3\n  cooldown: 10s\n",
			check: func(t *testing.T, c *Config) {
				if c.Breaker.FailureThreshold != 3 || c.Breaker.Cooldown.Std() != 10*time.Second {
					t.Fatalf("breaker = %+v", c.Breaker)
				}
			},
		},
		{name: "breaker threshold zero", yaml: "breaker:\n  failure_threshold: 0\n", wantErr: "failure_threshold"},
		{name: "breaker cooldown zero", yaml: "breaker:\n  cooldown: 0s\n", wantErr: "cooldown"},
		{name: "negative first byte timeout", yaml: validProviders + "models:\n  a:\n    - { provider: fake, model: m, first_byte_timeout: -1s }\n", wantErr: "first_byte_timeout"},
		{name: "unknown field", yaml: "server:\n  adr: \":1\"\n", wantErr: "adr"},
		{name: "unknown section", yaml: "pricing: {}\n", wantErr: "pricing"},
		{name: "bad duration", yaml: "server:\n  request_timeout: soon\n", wantErr: "invalid duration"},
		{name: "empty addr", yaml: "server:\n  addr: \"\"\n", wantErr: "server.addr"},
		{name: "negative body limit", yaml: "server:\n  max_body_bytes: -1\n", wantErr: "max_body_bytes"},
		{name: "zero shutdown timeout", yaml: "server:\n  shutdown_timeout: 0s\n", wantErr: "shutdown_timeout"},
		{
			name: "providers and models",
			yaml: validProviders + "models:\n  smart:\n    - { provider: fake, model: m1, first_byte_timeout: 15s }\n    - { provider: fake, model: m2 }\n",
			check: func(t *testing.T, c *Config) {
				ts := c.Models["smart"]
				if len(ts) != 2 || ts[0].Model != "m1" || ts[0].FirstByteTimeout.Std() != 15*time.Second || ts[1].FirstByteTimeout.Std() != DefaultFirstByteTimeout {
					t.Fatalf("targets = %+v", ts)
				}
				if got := c.Aliases(); len(got) != 1 || got[0] != "smart" {
					t.Fatalf("aliases = %v", got)
				}
			},
		},
		{
			name: "api key from env",
			yaml: "providers:\n  p: { type: openai, base_url: \"https://x.test/v1\", api_key_env: TEST_GW_KEY }\n",
			check: func(t *testing.T, c *Config) {
				if c.Providers["p"].APIKey() != "secret" {
					t.Fatal("api key not read from env")
				}
			},
		},
		{name: "unknown provider type", yaml: "providers:\n  p: { type: gemini, base_url: \"http://x\" }\n", wantErr: "type"},
		{name: "bad base_url scheme", yaml: "providers:\n  p: { type: openai, base_url: \"ftp://x\" }\n", wantErr: "base_url"},
		{name: "missing base_url", yaml: "providers:\n  p: { type: openai }\n", wantErr: "base_url"},
		{name: "unset key env", yaml: "providers:\n  p: { type: openai, base_url: \"http://x\", api_key_env: TEST_GW_UNSET }\n", wantErr: "TEST_GW_UNSET"},
		{name: "unknown provider in target", yaml: validProviders + "models:\n  a:\n    - { provider: nope, model: m }\n", wantErr: "nope"},
		{name: "alias without targets", yaml: validProviders + "models:\n  a: []\n", wantErr: "at least one target"},
		{name: "target without model", yaml: validProviders + "models:\n  a:\n    - { provider: fake }\n", wantErr: "model must not be empty"},
		{name: "unknown target field", yaml: validProviders + "models:\n  a:\n    - { provider: fake, model: m, weight: 3 }\n", wantErr: "weight"},
		{name: "anthropic type accepted", yaml: "providers:\n  a: { type: anthropic, base_url: \"https://api.anthropic.com\" }\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := Load(write(t, tt.yaml))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.check != nil {
				tt.check(t, c)
			}
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
		t.Fatal("expected error")
	}
}
