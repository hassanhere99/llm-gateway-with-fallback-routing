package router

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
)

func TestRetryable(t *testing.T) {
	status := func(c int) error { return &provider.Error{Provider: "p", StatusCode: c} }
	tests := []struct {
		name      string
		err       error
		retryable bool
		counts    bool
	}{
		{"nil", nil, false, false},
		{"network", &provider.Error{Provider: "p", Err: errors.New("connection refused")}, true, true},
		{"timeout", &provider.Error{Provider: "p", Timeout: true, Err: context.DeadlineExceeded}, true, true},
		{"timeout flag beats cancel", &provider.Error{Provider: "p", Timeout: true, Err: context.Canceled}, true, true},
		{"client cancel", &provider.Error{Provider: "p", Err: context.Canceled}, false, false},
		{"bare cancel", context.Canceled, false, false},
		{"plain error", errors.New("weird"), true, true},
		{"wrapped provider error", fmt.Errorf("x: %w", status(503)), true, true},
		{"408", status(408), true, false},
		{"409", status(409), true, false},
		{"429", status(429), true, true},
		{"500", status(500), true, true},
		{"502", status(502), true, true},
		{"503", status(503), true, true},
		{"504", status(504), true, true},
		{"529", status(529), true, true},
		{"401", status(401), true, true},
		{"403", status(403), true, true},
		{"400", status(400), false, false},
		{"404", status(404), false, false},
		{"413", status(413), false, false},
		{"422", status(422), false, false},
		{"418", status(418), false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Retryable(tt.err); got != tt.retryable {
				t.Errorf("Retryable = %v, want %v", got, tt.retryable)
			}
			if got := countsAgainstProvider(tt.err); got != tt.counts {
				t.Errorf("countsAgainstProvider = %v, want %v", got, tt.counts)
			}
		})
	}
}
