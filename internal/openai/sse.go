package openai

import (
	"bufio"
	"bytes"
	"io"
)

// Done is the payload of the last event in a complete stream.
const Done = "[DONE]"

// EventReader reads a streamed reply (server-sent events) one event at a
// time.
type EventReader struct {
	r *bufio.Reader
}

// NewEventReader reads events from r.
func NewEventReader(r io.Reader) *EventReader {
	return &EventReader{r: bufio.NewReader(r)}
}

// Next returns the data of the next event. It returns io.EOF when the
// stream ends cleanly between events, and io.ErrUnexpectedEOF when it ends
// in the middle of one.
func (e *EventReader) Next() ([]byte, error) {
	var data []byte
	started := false
	for {
		line, err := e.r.ReadBytes('\n')
		if err != nil {
			if err == io.EOF && (started || len(line) > 0) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		line = bytes.TrimRight(line, "\r\n")
		if len(line) == 0 {
			if started {
				return data, nil
			}
			continue // blank lines between events
		}
		if rest, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if started {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(rest, []byte(" "))...)
			started = true
		}
		// Comments and other fields carry nothing the gateway needs.
	}
}

// WriteEvent writes one event carrying data. Data that spans several lines
// goes out as several "data:" lines, which is how EventReader read it.
func WriteEvent(w io.Writer, data []byte) error {
	buf := make([]byte, 0, len(data)+8)
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		buf = append(buf, "data: "...)
		buf = append(buf, line...)
		buf = append(buf, '\n')
	}
	buf = append(buf, '\n')
	_, err := w.Write(buf)
	return err
}
