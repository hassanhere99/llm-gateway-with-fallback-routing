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

func TestLoad(t *testing.T) {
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
		{name: "unknown field", yaml: "server:\n  adr: \":1\"\n", wantErr: "adr"},
		{name: "unknown section", yaml: "providers: {}\n", wantErr: "providers"},
		{name: "bad duration", yaml: "server:\n  request_timeout: soon\n", wantErr: "invalid duration"},
		{name: "empty addr", yaml: "server:\n  addr: \"\"\n", wantErr: "server.addr"},
		{name: "negative body limit", yaml: "server:\n  max_body_bytes: -1\n", wantErr: "max_body_bytes"},
		{name: "zero shutdown timeout", yaml: "server:\n  shutdown_timeout: 0s\n", wantErr: "shutdown_timeout"},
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
			tt.check(t, c)
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
		t.Fatal("expected error")
	}
}
