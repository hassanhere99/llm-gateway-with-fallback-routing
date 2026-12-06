package provider

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestLimitBody(t *testing.T) {
	tests := []struct {
		name    string
		size    int
		wantErr bool
	}{
		{"empty", 0, false},
		{"small", 1024, false},
		{"exactly the cap", MaxResponseBytes, false},
		{"one byte over", MaxResponseBytes + 1, true},
		{"far over", 2 * MaxResponseBytes, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n, err := io.Copy(io.Discard, LimitBody(strings.NewReader(strings.Repeat("a", tt.size))))
			if tt.wantErr {
				if !errors.Is(err, ErrResponseTooLarge) {
					t.Fatalf("err = %v, want ErrResponseTooLarge", err)
				}
				return
			}
			if err != nil || n != int64(tt.size) {
				t.Fatalf("copied %d bytes, err %v; want %d, nil", n, err, tt.size)
			}
		})
	}
}
