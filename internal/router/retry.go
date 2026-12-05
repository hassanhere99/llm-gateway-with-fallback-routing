package router

import (
	"context"
	"errors"
	"net/http"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/provider"
)

// Retryable reports whether trying the next target can help. Bad-request style 4xx
// are not retryable (another provider would reject them too); 401/403 are, because they
// mean our own key for that provider is wrong, not the client's request.
func Retryable(err error) bool {
	if err == nil {
		return false
	}
	var pe *provider.Error
	if errors.As(err, &pe) {
		if pe.Timeout {
			return true
		}
		if pe.StatusCode == 0 {
			return !errors.Is(err, context.Canceled)
		}
		switch pe.StatusCode {
		case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests,
			http.StatusUnauthorized, http.StatusForbidden, 529:
			return true
		}
		return pe.StatusCode >= 500
	}
	return !errors.Is(err, context.Canceled)
}

// countsAgainstProvider reports whether err is the provider's fault, as opposed to a
// retryable-but-not-its-health error (408, 409) or a client mistake.
func countsAgainstProvider(err error) bool {
	if !Retryable(err) {
		return false
	}
	var pe *provider.Error
	if errors.As(err, &pe) && (pe.StatusCode == http.StatusRequestTimeout || pe.StatusCode == http.StatusConflict) {
		return false
	}
	return true
}
