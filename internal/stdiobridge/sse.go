package stdiobridge

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"mime"
	"strings"
)

// maxFrame bounds one message in either direction (FR-014).
const maxFrame = 32 << 20

var errFrameTooLarge = errors.New("message exceeds 32 MiB")

// sseReader parses text/event-stream (FR-014): data lines are folded with
// "\n", CRLF / LF / CR line endings are accepted and comments ignored. Event
// ids are never used (the bridge never resumes a stream, FR-009a).
type sseReader struct {
	r       *bufio.Reader
	started bool
	skipLF  bool // the previous line ended in CR: a following LF belongs to it
}

func newSSEReader(r io.Reader) *sseReader {
	return &sseReader{r: bufio.NewReaderSize(r, 64<<10)}
}

// next returns the data of the next event that carries data. An event is
// reported only at its terminating blank line, so a stream that breaks in
// the middle of an event yields nothing of it.
func (s *sseReader) next() ([]byte, error) {
	var data []byte
	hasData := false
	for {
		limit := maxFrame - len(data) // the event as a whole is bounded
		if hasData {
			limit--
		}
		line, err := s.readLine(limit)
		if err != nil {
			return nil, err
		}
		if len(line) == 0 {
			if hasData {
				return data, nil
			}
			continue
		}
		if line[0] == ':' {
			continue
		}
		field, value := line, []byte(nil)
		if i := bytes.IndexByte(line, ':'); i >= 0 {
			field, value = line[:i], line[i+1:]
			if len(value) > 0 && value[0] == ' ' {
				value = value[1:]
			}
		}
		if string(field) != "data" {
			continue
		}
		sep := 0
		if hasData {
			sep = 1
		}
		if len(data)+sep+len(value) > maxFrame { // checked before growing
			return nil, errFrameTooLarge
		}
		if hasData {
			data = append(data, '\n')
		}
		data = append(data, value...)
		hasData = true
	}
}

// readLine reads one line ending in CRLF, LF or CR. A line ending in CR is
// returned at once (never waiting for the next byte); an LF that follows it
// is skipped on the next call. A leading UTF-8 BOM of the stream is ignored.
// Only data lines are kept and their payload bounded by limit: a comment or any other
// field is discarded as it is read and returned as ":", so it never counts
// against the event's payload budget.
func (s *sseReader) readLine(limit int) ([]byte, error) {
	var line []byte
	ignore := false
	for {
		b, err := s.r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		if !s.started {
			s.started = true
			if b == 0xEF {
				if nb, err := s.r.Peek(2); err == nil && nb[0] == 0xBB && nb[1] == 0xBF {
					_, _ = s.r.Discard(2)
					continue
				}
			}
		}
		if s.skipLF {
			s.skipLF = false
			if b == '\n' {
				continue
			}
		}
		switch b {
		case '\n', '\r':
			s.skipLF = b == '\r'
			if ignore {
				return []byte{':'}, nil
			}
			return line, nil
		}
		if ignore {
			continue
		}
		if (len(line) < len(sseData) && b != sseData[len(line)]) || (len(line) == len(sseData) && b != ':') {
			ignore = true // a comment or a field other than data
			continue
		}
		// limit bounds the payload: "data:" plus at most one leading space
		// are not part of it. Exceeding it fails at once, without waiting
		// for the end of the line.
		maxLen := limit + len(sseData) + 1
		if (len(line) > len(sseData)+1 && line[len(sseData)+1] == ' ') ||
			(len(line) == len(sseData)+1 && b == ' ') { // the optional space itself
			maxLen++
		}
		if len(line) >= maxLen {
			return nil, errFrameTooLarge
		}
		line = append(line, b)
	}
}

const sseData = "data"

// isEventStream reports whether a Content-Type is text/event-stream.
func isEventStream(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	return err == nil && strings.EqualFold(mt, "text/event-stream")
}
