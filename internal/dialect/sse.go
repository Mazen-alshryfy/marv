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

	// OnLine, if set, is called after every complete line read from the stream (comment
	// keepalives and blank separators included), before Next returns. comment reports
	// whether the line was an SSE comment such as ": OPENROUTER PROCESSING". Callers use
	// it to keep idle timers alive and to forward keepalives while Next is still waiting
	// for a whole event.
	OnLine func(comment bool)
}

// NewSSEReader wraps r with a per-event byte cap (<=0 disables the cap).
func NewSSEReader(r *bufio.Reader, maxEventBytes int) *SSEReader {
	return &SSEReader{r: r, maxBytes: maxEventBytes}
}

// readLine reads one line (including its trailing '\n', if any) without buffering more
// than budget bytes when the cap is enabled: ReadSlice returns at most one bufio buffer's
// worth per call, so the cap is checked per fragment instead of after an unbounded read.
func (sr *SSEReader) readLine(budget int) ([]byte, error) {
	var line []byte
	for {
		frag, err := sr.r.ReadSlice('\n')
		if sr.maxBytes > 0 && len(line)+len(frag) > budget {
			return nil, ErrSSEEventTooLarge
		}
		line = append(line, frag...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return line, err
	}
}

// Next reads the next complete SSE event. On clean stream termination after all events
// are returned, Next returns io.EOF. An event still being accumulated when the stream
// ends is returned as-is (lenient about a missing final blank line); truncation is
// detected by the stream translators from the dialect's terminal events, not from SSE
// framing, and a half-received JSON payload fails to decode in Feed.
func (sr *SSEReader) Next() (eventName string, data []byte, err error) {
	var dataBuf bytes.Buffer
	hasData := false
	totalBytes := 0

	for {
		line, rErr := sr.readLine(sr.maxBytes - totalBytes)
		if errors.Is(rErr, ErrSSEEventTooLarge) {
			return "", nil, rErr
		}
		if len(line) > 0 {
			totalBytes += len(line)

			trimmed := bytes.TrimRight(line, "\r\n")
			isComment := len(trimmed) > 0 && trimmed[0] == ':'
			if sr.OnLine != nil && rErr == nil {
				sr.OnLine(isComment)
			}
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
			if isComment {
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
