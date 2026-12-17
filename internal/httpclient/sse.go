package httpclient

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
)

const defaultMaxSSEEventBytes = 4 << 20 // 4 MiB

// ErrSSEEventTooLarge is returned when an SSE line or accumulated event exceeds maxEventBytes.
var ErrSSEEventTooLarge = errors.New("sse event exceeds maximum allowed bytes")

// SSEEvent represents a single parsed Server-Sent Event frame.
type SSEEvent struct {
	Event string
	Data  string
}

// SSEScanner parses an OpenAI-style SSE stream with strict memory bounds. The
// stream is complete only when it ends with "data: [DONE]"; reaching EOF first
// means the connection was cut, and Err reports io.ErrUnexpectedEOF.
type SSEScanner struct {
	reader        *bufio.Reader
	maxEventBytes int
	current       SSEEvent
	err           error
	done          bool
}

// NewSSEScanner constructs an SSEScanner over r capping each frame at maxEventBytes.
func NewSSEScanner(r io.Reader, maxEventBytes int) *SSEScanner {
	if maxEventBytes <= 0 {
		maxEventBytes = defaultMaxSSEEventBytes
	}
	return &SSEScanner{
		reader:        bufio.NewReaderSize(r, min(32*1024, maxEventBytes+64)),
		maxEventBytes: maxEventBytes,
	}
}

// Event returns the most recently scanned SSE frame.
func (s *SSEScanner) Event() SSEEvent { return s.current }

// Err returns the first fatal scan error: a read error, ErrSSEEventTooLarge, or
// io.ErrUnexpectedEOF when the stream ended before "data: [DONE]".
func (s *SSEScanner) Err() error { return s.err }

// Done reports whether the stream terminated via a "data: [DONE]" frame.
func (s *SSEScanner) Done() bool { return s.done }

// Next advances to the next SSE event frame. An event is dispatched only at its
// terminating blank line, so a frame cut off by EOF is never returned.
func (s *SSEScanner) Next() bool {
	if s.err != nil || s.done {
		return false
	}

	var eventName string
	var dataBuf strings.Builder
	hasData := false
	usedBytes := 0

	for {
		line, err := s.readBoundedLine(s.maxEventBytes - usedBytes)
		if errors.Is(err, io.EOF) {
			// Tolerate servers that close right after "data: [DONE]" without the blank line.
			if hasData && dataBuf.String() == "[DONE]" {
				s.done = true
			} else {
				s.err = io.ErrUnexpectedEOF
			}
			return false
		}
		if err != nil {
			s.err = err
			return false
		}
		usedBytes += len(line)

		if line == "" {
			if !hasData {
				eventName = ""
				usedBytes = 0
				continue
			}
			payload := dataBuf.String()
			if payload == "[DONE]" {
				s.done = true
				return false
			}
			s.current = SSEEvent{Event: eventName, Data: payload}
			return true
		}
		if line[0] == ':' {
			continue // comment / heartbeat
		}

		field, val := splitSSEField(line)
		switch field {
		case "event":
			eventName = val
		case "data":
			if hasData {
				dataBuf.WriteByte('\n')
			}
			dataBuf.WriteString(val)
			hasData = true
		}
	}
}

// readBoundedLine returns the next line without its line ending, or io.EOF once
// the stream has no more bytes.
func (s *SSEScanner) readBoundedLine(remainingBudget int) (string, error) {
	var buf bytes.Buffer
	for {
		frag, isPrefix, err := s.reader.ReadLine()
		if err != nil {
			return "", err
		}
		if buf.Len()+len(frag) > remainingBudget {
			return "", ErrSSEEventTooLarge
		}
		buf.Write(frag)
		if !isPrefix {
			return buf.String(), nil
		}
	}
}

func splitSSEField(line string) (field, value string) {
	colon := strings.IndexByte(line, ':')
	if colon < 0 {
		return line, ""
	}
	field = line[:colon]
	value = line[colon+1:]
	value = strings.TrimPrefix(value, " ")
	return field, value
}
