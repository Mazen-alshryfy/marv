package dialect

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
)

// ErrSSEEventTooLarge is returned when a single SSE event (or leading comments before
// an event) exceeds the configured byte limit.
var ErrSSEEventTooLarge = errors.New("upstream SSE event exceeded byte limit")

// SSEReader reads complete Server-Sent Events from a buffered stream, ignoring comment
// keepalives (lines starting with ':') and joining multi-line `data:` payloads per the
// W3C EventSource specification.
type SSEReader struct {
	r        *bufio.Reader
	maxBytes int
}

// NewSSEReader wraps r with a per-event byte cap (<=0 disables the cap).
func NewSSEReader(r *bufio.Reader, maxEventBytes int) *SSEReader {
	return &SSEReader{r: r, maxBytes: maxEventBytes}
}

// Next reads the next complete SSE event. On clean stream termination after all events
// are returned, Next returns io.EOF.
func (sr *SSEReader) Next() (eventName string, data []byte, err error) {
	var dataBuf bytes.Buffer
	hasData := false
	totalBytes := 0

	for {
		line, rErr := sr.r.ReadBytes('\n')
		if len(line) > 0 {
			totalBytes += len(line)
			if sr.maxBytes > 0 && totalBytes > sr.maxBytes {
				return "", nil, ErrSSEEventTooLarge
			}

			trimmed := bytes.TrimRight(line, "\r\n")
			if len(trimmed) == 0 {
				if hasData {
					return eventName, dataBuf.Bytes(), nil
				}
				// Reset event name across empty lines with no data.
				eventName = ""
				continue
			}

			// Comment / keepalive line (e.g. ": OPENROUTER PROCESSING"): ignore without
			// emitting an event or resetting accumulated event fields.
			if trimmed[0] == ':' {
				continue
			}

			field, val, hasColon := bytes.Cut(trimmed, []byte(":"))
			if hasColon && len(val) > 0 && val[0] == ' ' {
				val = val[1:]
			}

			switch string(field) {
			case "event":
				eventName = strings.TrimSpace(string(val))
			case "data":
				if hasData {
					dataBuf.WriteByte('\n')
				}
				dataBuf.Write(val)
				hasData = true
			}
		}

		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				if hasData {
					return eventName, dataBuf.Bytes(), nil
				}
				return "", nil, io.EOF
			}
			return "", nil, rErr
		}
	}
}
