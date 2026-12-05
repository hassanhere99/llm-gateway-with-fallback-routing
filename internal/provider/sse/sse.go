// Package sse reads server-sent events, shared by the provider adapters.
package sse

import (
	"bufio"
	"errors"
	"io"
	"strings"
)

// maxLineBytes bounds a single SSE line so a broken upstream cannot make us buffer
// without limit.
const maxLineBytes = 4 << 20

// Event is one dispatched server-sent event.
type Event struct {
	// Name is the `event:` field, empty when the upstream sent none.
	Name string
	// Data is the `data:` lines joined with "\n".
	Data string
}

// Reader yields events from an SSE body.
type Reader struct {
	r *bufio.Reader
}

// NewReader wraps body.
func NewReader(body io.Reader) *Reader {
	return &Reader{r: bufio.NewReaderSize(body, 64<<10)}
}

// Next returns the next event that carries data. Comments, id:, retry: and data-less
// events are skipped. It returns io.EOF when the body ends cleanly; a final event not
// terminated by a blank line is still delivered, since truncation is detected by the
// caller from the missing terminal marker, not by framing.
func (r *Reader) Next() (Event, error) {
	var ev Event
	var data []string
	for {
		line, err := r.readLine()
		if err != nil {
			if errors.Is(err, io.EOF) && len(data) > 0 {
				ev.Data = strings.Join(data, "\n")
				return ev, nil
			}
			return Event{}, err
		}
		if line == "" {
			if len(data) > 0 {
				ev.Data = strings.Join(data, "\n")
				return ev, nil
			}
			ev = Event{}
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			ev.Name = value
		case "data":
			data = append(data, value)
		}
	}
}

// readLine returns the next line without its terminator, joining buffer-sized fragments
// so arbitrarily long lines work, up to maxLineBytes.
func (r *Reader) readLine() (string, error) {
	var buf []byte
	for {
		frag, isPrefix, err := r.r.ReadLine()
		if err != nil {
			return "", err
		}
		buf = append(buf, frag...)
		if len(buf) > maxLineBytes {
			return "", errors.New("SSE line too long")
		}
		if !isPrefix {
			return string(buf), nil
		}
	}
}
