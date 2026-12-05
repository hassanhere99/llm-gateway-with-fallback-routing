package sse

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestReader(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []Event
	}{
		{"data only", "data: a\n\ndata: b\n\n", []Event{{Data: "a"}, {Data: "b"}}},
		{"named events, CRLF", "event: x\r\ndata: {\"a\":1}\r\n\r\nevent: y\r\ndata:2\r\n\r\n", []Event{{"x", `{"a":1}`}, {"y", "2"}}},
		{"comments and other fields skipped", ": ping\n\nid: 1\nretry: 5\ndata: a\n\n", []Event{{Data: "a"}}},
		{"multi-line data", "data: a\ndata: b\n\n", []Event{{Data: "a\nb"}}},
		{"event name does not leak into data-less event", "event: ping\n\ndata: a\n\n", []Event{{Data: "a"}}},
		{"unterminated last event delivered", "data: a", []Event{{Data: "a"}}},
		{"long line", "data: " + strings.Repeat("x", 200_000) + "\n\n", []Event{{Data: strings.Repeat("x", 200_000)}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewReader(strings.NewReader(tt.in))
			for i, want := range tt.want {
				got, err := r.Next()
				if err != nil || got != want {
					t.Fatalf("event %d = %+v, %v; want %+v", i, got, err, want)
				}
			}
			if _, err := r.Next(); !errors.Is(err, io.EOF) {
				t.Fatalf("tail err = %v, want EOF", err)
			}
		})
	}
}
