package passthrough

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strings"
)

// overlayStream transforms one bounded SSE event at a time in the proxy's copy
// loop. No background reader outlives cancellation or consumes future events.
type overlayStream struct {
	body       io.ReadCloser
	reader     *bufio.Reader
	overlay    *nativeOverlay
	pending    *bytes.Reader
	done       bool
	skipLF     bool
	eventLimit int
}

func newOverlayStream(body io.ReadCloser, overlay *nativeOverlay) *overlayStream {
	return &overlayStream{body: body, reader: bufio.NewReader(body), overlay: overlay}
}

func (s *overlayStream) Close() error {
	return s.body.Close()
}

func (s *overlayStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for s.pending == nil || s.pending.Len() == 0 {
		if s.done {
			return s.reader.Read(p)
		}
		event, err := s.readEvent()
		if len(event) == 0 {
			return 0, err
		}
		// A partial event at EOF is not dispatched by SSE clients.
		if err == io.EOF {
			s.done = true
			s.pending = bytes.NewReader(event)
			break
		}
		if err != nil {
			return 0, err
		}
		transformed, err := s.transformEvent(event)
		if err != nil {
			return 0, err
		}
		s.pending = bytes.NewReader(transformed)
	}
	return s.pending.Read(p)
}

func (s *overlayStream) readEvent() ([]byte, error) {
	var event []byte
	lineBytes := 0
	limit := s.eventLimit
	if limit == 0 {
		limit = overlayInspectBytes
	}
	for {
		b, err := s.reader.ReadByte()
		if err != nil {
			return event, err
		}
		event = append(event, b)
		if len(event) > limit {
			return nil, fmt.Errorf("native MCP Apps SSE event exceeds inspection limit")
		}
		if s.skipLF {
			s.skipLF = false
			if b == '\n' {
				continue
			}
		}
		if b != '\r' && b != '\n' {
			lineBytes++
			continue
		}
		s.skipLF = b == '\r'
		if lineBytes == 0 {
			// Do not wait for an optional LF after CR: CR alone is a valid
			// delimiter and heartbeats must flush even on an idle stream.
			if s.skipLF && s.reader.Buffered() > 0 {
				next, err := s.reader.Peek(1)
				if err != nil {
					return event, err
				}
				if next[0] == '\n' {
					if _, err := s.reader.ReadByte(); err != nil {
						return event, err
					}
					event = append(event, '\n')
					s.skipLF = false
				}
			}
			return event, nil
		}
		lineBytes = 0
	}
}

func overlayEventLines(event []byte) [][]byte {
	var lines [][]byte
	start := 0
	for i := 0; i < len(event); i++ {
		if event[i] != '\r' && event[i] != '\n' {
			continue
		}
		if event[i] == '\r' && i+1 < len(event) && event[i+1] == '\n' {
			i++
		}
		lines = append(lines, event[start:i+1])
		start = i + 1
	}
	if start < len(event) {
		lines = append(lines, event[start:])
	}
	return lines
}

type overlayEvent struct {
	lines     [][]byte
	data      []byte
	dataBytes int
	firstData int
	eventType string
}

func (e overlayEvent) message() bool {
	return e.firstData >= 0 && (e.eventType == "" || e.eventType == "message")
}

func parseOverlayEvent(event []byte) overlayEvent {
	lines := overlayEventLines(event)
	parsed := overlayEvent{lines: lines, firstData: -1}
	for i, line := range lines {
		field := strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")
		if field == "event" {
			parsed.eventType = ""
		} else if strings.HasPrefix(field, "event:") {
			parsed.eventType = strings.TrimPrefix(field[len("event:"):], " ")
		}
		value, ok := overlayDataLine(line)
		if !ok {
			continue
		}
		if parsed.firstData < 0 {
			parsed.firstData = i
		} else {
			parsed.data = append(parsed.data, '\n')
		}
		parsed.data = append(parsed.data, value...)
		parsed.dataBytes += len(line)
	}
	return parsed
}

func (s *overlayStream) transformEvent(event []byte) ([]byte, error) {
	parsed := parseOverlayEvent(event)
	if !parsed.message() {
		return event, nil
	}
	// All original non-data fields (including event IDs and comments) remain,
	// plus one compact replacement data field with its actual SSE framing.
	eol := []byte{'\n'}
	if bytes.HasSuffix(parsed.lines[parsed.firstData], []byte{'\r', '\n'}) {
		eol = []byte{'\r', '\n'}
	} else if bytes.HasSuffix(parsed.lines[parsed.firstData], []byte{'\r'}) {
		eol = []byte{'\r'}
	}
	framing := len(event) - parsed.dataBytes + len("data: ") + len(eol)
	if s.skipLF {
		framing++
	}
	transformed, matched := s.overlay.transform(parsed.data, framing)
	if !matched {
		return event, nil
	}
	s.done = true
	if bytes.Equal(parsed.data, transformed) {
		return event, nil
	}
	if s.overlay.method == "resources/read" && len(transformed)+framing > overlayResponseBytes {
		return nil, fmt.Errorf("native MCP Apps resource response framing exceeds limit")
	}
	var out bytes.Buffer
	for i, line := range parsed.lines {
		if _, ok := overlayDataLine(line); ok {
			if i == parsed.firstData {
				out.WriteString("data: ")
				out.Write(transformed)
				out.Write(eol)
			}
			continue
		}
		out.Write(line)
	}
	return out.Bytes(), nil
}
