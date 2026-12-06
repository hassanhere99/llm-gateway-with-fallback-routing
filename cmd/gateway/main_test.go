package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPortOf(t *testing.T) {
	tests := []struct{ addr, want string }{
		{":8080", "8080"},
		{":9000", "9000"},
		{"0.0.0.0:7001", "7001"},
		{"[::]:7002", "7002"},
		{"localhost:7003", "7003"},
		{"", "8080"},
		{"nonsense", "8080"},
		{"host:", "8080"},
	}
	for _, tt := range tests {
		if got := portOf(tt.addr); got != tt.want {
			t.Errorf("portOf(%q) = %q, want %q", tt.addr, got, tt.want)
		}
	}
}

func TestHealthcheckPort(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(cfg, []byte("server:\n  addr: \":9123\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, env, config, want string
	}{
		{"explicit env wins", "7777", cfg, "7777"},
		{"from config", "", cfg, "9123"},
		{"unreadable config falls back", "", filepath.Join(t.TempDir(), "missing.yaml"), "8080"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GATEWAY_HEALTHCHECK_ADDR", tt.env)
			t.Setenv("GATEWAY_CONFIG", tt.config)
			if got := healthcheckPort(); got != tt.want {
				t.Fatalf("port = %q, want %q", got, tt.want)
			}
		})
	}
}
