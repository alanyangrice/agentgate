package openai

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestEventReader(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    []string
		wantErr error
	}{
		{"events then clean end", "data: one\n\ndata: two\n\n", []string{"one", "two"}, io.EOF},
		{"carriage returns and comments", ": ping\r\ndata: one\r\n\r\n", []string{"one"}, io.EOF},
		{"no space after the colon", "data:one\n\n", []string{"one"}, io.EOF},
		{"several data lines join", "data: a\ndata: b\n\n", []string{"a\nb"}, io.EOF},
		{"cut off inside an event", "data: one\n\ndata: tw", []string{"one"}, io.ErrUnexpectedEOF},
		{"cut off before the blank line", "data: one\n", nil, io.ErrUnexpectedEOF},
		{"empty stream", "", nil, io.EOF},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewEventReader(strings.NewReader(tt.in))
			var got []string
			var err error
			for {
				var data []byte
				if data, err = r.Next(); err != nil {
					break
				}
				got = append(got, string(data))
			}
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("ended with %v, want %v", err, tt.wantErr)
			}
			if strings.Join(got, "|") != strings.Join(tt.want, "|") {
				t.Errorf("got events %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWriteEventRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	events := []string{`{"a":1}`, "two\nlines", Done}
	for _, s := range events {
		if err := WriteEvent(&buf, []byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	r := NewEventReader(&buf)
	for _, want := range events {
		got, err := r.Next()
		if err != nil || string(got) != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}
}
