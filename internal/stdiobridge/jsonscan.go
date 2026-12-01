package stdiobridge

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// maxDepth bounds JSON nesting (FR-007: deeper than 1,000 levels is invalid).
const maxDepth = 1000

var errInvalidJSON = errors.New("invalid JSON")

// errDuplicate is returned for a duplicate member name at any depth (FR-014).
var errDuplicate = errors.New("duplicate member name")

// scanner validates one JSON value strictly (RFC 8259 grammar), rejects
// duplicate member names at any depth and reports whether any decoded member
// name or string value contains the credential. Decoding every string means
// neither an escape (c) nor a duplicate member can hide an occurrence
// (FR-005); the caller also scans the raw bytes, which covers number lexemes.
type scanner struct {
	buf       []byte
	pos       int
	cred      []byte
	credFound bool
	depth     int
	scratch   []byte
}

// validateJSON checks that buf holds exactly one JSON value (surrounding
// whitespace allowed) and returns whether the credential occurs in a decoded
// string or member name.
func validateJSON(buf []byte, cred string) (credFound bool, err error) {
	s := &scanner{buf: buf, cred: []byte(cred)}
	s.skipWS()
	if err := s.value(); err != nil {
		return false, err
	}
	s.skipWS()
	if s.pos != len(s.buf) {
		return false, errInvalidJSON
	}
	return s.credFound, nil
}

func (s *scanner) skipWS() {
	for s.pos < len(s.buf) {
		switch s.buf[s.pos] {
		case ' ', '\t', '\n', '\r':
			s.pos++
		default:
			return
		}
	}
}

func (s *scanner) value() error {
	if s.pos >= len(s.buf) {
		return errInvalidJSON
	}
	switch c := s.buf[s.pos]; {
	case c == '{':
		return s.object()
	case c == '[':
		return s.array()
	case c == '"':
		_, err := s.str()
		return err
	case c == 't':
		return s.lit("true")
	case c == 'f':
		return s.lit("false")
	case c == 'n':
		return s.lit("null")
	case c == '-' || (c >= '0' && c <= '9'):
		_, err := s.number()
		return err
	}
	return errInvalidJSON
}

func (s *scanner) lit(word string) error {
	if !bytes.HasPrefix(s.buf[s.pos:], []byte(word)) {
		return errInvalidJSON
	}
	s.pos += len(word)
	return nil
}

func (s *scanner) object() error {
	s.depth++
	if s.depth > maxDepth {
		return errInvalidJSON
	}
	s.pos++ // {
	s.skipWS()
	var names map[string]struct{}
	if s.pos < len(s.buf) && s.buf[s.pos] == '}' {
		s.pos++
		s.depth--
		return nil
	}
	for {
		s.skipWS()
		if s.pos >= len(s.buf) || s.buf[s.pos] != '"' {
			return errInvalidJSON
		}
		name, err := s.str()
		if err != nil {
			return err
		}
		if names == nil {
			names = make(map[string]struct{}, 4)
		}
		if _, dup := names[name]; dup {
			return errDuplicate
		}
		names[name] = struct{}{}
		s.skipWS()
		if s.pos >= len(s.buf) || s.buf[s.pos] != ':' {
			return errInvalidJSON
		}
		s.pos++
		s.skipWS()
		if err := s.value(); err != nil {
			return err
		}
		s.skipWS()
		if s.pos >= len(s.buf) {
			return errInvalidJSON
		}
		switch s.buf[s.pos] {
		case ',':
			s.pos++
		case '}':
			s.pos++
			s.depth--
			return nil
		default:
			return errInvalidJSON
		}
	}
}

func (s *scanner) array() error {
	s.depth++
	if s.depth > maxDepth {
		return errInvalidJSON
	}
	s.pos++ // [
	s.skipWS()
	if s.pos < len(s.buf) && s.buf[s.pos] == ']' {
		s.pos++
		s.depth--
		return nil
	}
	for {
		s.skipWS()
		if err := s.value(); err != nil {
			return err
		}
		s.skipWS()
		if s.pos >= len(s.buf) {
			return errInvalidJSON
		}
		switch s.buf[s.pos] {
		case ',':
			s.pos++
		case ']':
			s.pos++
			s.depth--
			return nil
		default:
			return errInvalidJSON
		}
	}
}

// str parses a string token at s.pos and returns its decoded value. The
// decoded value is checked for the credential.
func (s *scanner) str() (string, error) {
	start := s.pos
	s.pos++ // opening quote
	s.scratch = s.scratch[:0]
	for {
		if s.pos >= len(s.buf) {
			return "", errInvalidJSON
		}
		c := s.buf[s.pos]
		switch {
		case c == '"':
			s.pos++
			if len(s.cred) > 0 && bytes.Contains(s.scratch, s.cred) {
				s.credFound = true
			}
			_ = start
			return string(s.scratch), nil
		case c == '\\':
			if s.pos+1 >= len(s.buf) {
				return "", errInvalidJSON
			}
			e := s.buf[s.pos+1]
			s.pos += 2
			switch e {
			case '"', '\\', '/':
				s.scratch = append(s.scratch, e)
			case 'b':
				s.scratch = append(s.scratch, '\b')
			case 'f':
				s.scratch = append(s.scratch, '\f')
			case 'n':
				s.scratch = append(s.scratch, '\n')
			case 'r':
				s.scratch = append(s.scratch, '\r')
			case 't':
				s.scratch = append(s.scratch, '\t')
			case 'u':
				r, ok := s.hex4()
				if !ok {
					return "", errInvalidJSON
				}
				if utf16.IsSurrogate(r) {
					// A high surrogate followed by \uDC00-\uDFFF forms one rune.
					if s.pos+6 <= len(s.buf) && s.buf[s.pos] == '\\' && s.buf[s.pos+1] == 'u' {
						save := s.pos
						s.pos += 2
						r2, ok2 := s.hex4()
						if ok2 {
							if dec := utf16.DecodeRune(r, r2); dec != utf8.RuneError {
								s.scratch = utf8.AppendRune(s.scratch, dec)
								continue
							}
						}
						s.pos = save
					}
					s.scratch = utf8.AppendRune(s.scratch, utf8.RuneError)
					continue
				}
				s.scratch = utf8.AppendRune(s.scratch, r)
			default:
				return "", errInvalidJSON
			}
		case c < 0x20:
			return "", errInvalidJSON
		default:
			s.scratch = append(s.scratch, c)
			s.pos++
		}
	}
}

func (s *scanner) hex4() (rune, bool) {
	if s.pos+4 > len(s.buf) {
		return 0, false
	}
	v, err := strconv.ParseUint(string(s.buf[s.pos:s.pos+4]), 16, 32)
	if err != nil {
		return 0, false
	}
	s.pos += 4
	return rune(v), true
}

// number parses a JSON number token and returns its lexeme.
func (s *scanner) number() ([]byte, error) {
	start := s.pos
	if s.buf[s.pos] == '-' {
		s.pos++
	}
	if s.pos >= len(s.buf) {
		return nil, errInvalidJSON
	}
	switch c := s.buf[s.pos]; {
	case c == '0':
		s.pos++
	case c >= '1' && c <= '9':
		for s.pos < len(s.buf) && isDigit(s.buf[s.pos]) {
			s.pos++
		}
	default:
		return nil, errInvalidJSON
	}
	if s.pos < len(s.buf) && s.buf[s.pos] == '.' {
		s.pos++
		n := 0
		for s.pos < len(s.buf) && isDigit(s.buf[s.pos]) {
			s.pos++
			n++
		}
		if n == 0 {
			return nil, errInvalidJSON
		}
	}
	if s.pos < len(s.buf) && (s.buf[s.pos] == 'e' || s.buf[s.pos] == 'E') {
		s.pos++
		if s.pos < len(s.buf) && (s.buf[s.pos] == '+' || s.buf[s.pos] == '-') {
			s.pos++
		}
		n := 0
		for s.pos < len(s.buf) && isDigit(s.buf[s.pos]) {
			s.pos++
			n++
		}
		if n == 0 {
			return nil, errInvalidJSON
		}
	}
	return s.buf[start:s.pos], nil
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// member is one member of an object: its decoded name and the raw bytes of
// its value (a sub-slice of the object's buffer).
type member struct {
	name  string
	value []byte
	start int // offset of the value in the scanned buffer
}

// objectMembers returns the members of the object in buf (already validated
// by validateJSON) without descending into their values. ok is false when buf
// is not an object.
func objectMembers(buf []byte) (members []member, ok bool) {
	s := &scanner{buf: buf}
	s.skipWS()
	if s.pos >= len(buf) || buf[s.pos] != '{' {
		return nil, false
	}
	s.pos++
	s.skipWS()
	if s.pos < len(buf) && buf[s.pos] == '}' {
		return nil, true
	}
	for {
		s.skipWS()
		name, err := s.str()
		if err != nil {
			return nil, false
		}
		s.skipWS()
		s.pos++ // ':'
		s.skipWS()
		start := s.pos
		if err := s.value(); err != nil {
			return nil, false
		}
		members = append(members, member{name: name, value: buf[start:s.pos], start: start})
		s.skipWS()
		if s.pos >= len(buf) {
			return nil, false
		}
		if buf[s.pos] == '}' {
			return members, true
		}
		s.pos++ // ','
	}
}

// lookup returns the value of the named member, or nil.
func lookup(members []member, name string) []byte {
	for _, m := range members {
		if m.name == name {
			return m.value
		}
	}
	return nil
}

// caseCollision reports whether the members contain a name that equals one of
// the protocol names only when case is ignored, or two names that collide
// that way (FR-014): Go's default decoding matches names case-insensitively,
// so the bridge and the core could otherwise read different members.
func caseCollision(members []member, protocolNames ...string) bool {
	for i, m := range members {
		for _, p := range protocolNames {
			if m.name != p && strings.EqualFold(m.name, p) {
				return true
			}
		}
		for _, o := range members[i+1:] {
			if strings.EqualFold(m.name, o.name) {
				return true
			}
		}
	}
	return false
}

// valueKind classifies a raw JSON value by its first byte.
func valueKind(v []byte) byte {
	v = bytes.TrimLeft(v, " \t\r\n")
	if len(v) == 0 {
		return 0
	}
	switch c := v[0]; {
	case c == '{':
		return 'o'
	case c == '[':
		return 'a'
	case c == '"':
		return 's'
	case c == 't' || c == 'f':
		return 'b'
	case c == 'n':
		return 'z'
	default:
		return 'n'
	}
}

// decodeString decodes a raw JSON string token (already validated).
func decodeString(v []byte) string {
	s := &scanner{buf: v}
	str, err := s.str()
	if err != nil {
		return ""
	}
	return str
}

// canonicalNumber returns a canonical form of a JSON number lexeme so that
// equal values compare equal (1 = 1.0 = 1e0, 10 = 1e1, -0 = 0) without ever
// expanding the exponent (FR-014). ok is false for a lexeme over 64
// characters or an exponent magnitude over 1,000.
func canonicalNumber(lex []byte) (string, bool) {
	if len(lex) > 64 {
		return "", false
	}
	neg := false
	i := 0
	if i < len(lex) && lex[i] == '-' {
		neg = true
		i++
	}
	var digits []byte
	exp := 0
	for i < len(lex) && isDigit(lex[i]) {
		digits = append(digits, lex[i])
		i++
	}
	if i < len(lex) && lex[i] == '.' {
		i++
		for i < len(lex) && isDigit(lex[i]) {
			digits = append(digits, lex[i])
			exp--
			i++
		}
	}
	if i < len(lex) && (lex[i] == 'e' || lex[i] == 'E') {
		i++
		esign := 1
		if i < len(lex) && (lex[i] == '+' || lex[i] == '-') {
			if lex[i] == '-' {
				esign = -1
			}
			i++
		}
		e := 0
		for i < len(lex) && isDigit(lex[i]) {
			e = e*10 + int(lex[i]-'0')
			if e > 1000 {
				return "", false
			}
			i++
		}
		exp += esign * e
	}
	// Strip leading zeros, then trailing zeros into the exponent.
	k := 0
	for k < len(digits) && digits[k] == '0' {
		k++
	}
	digits = digits[k:]
	for len(digits) > 0 && digits[len(digits)-1] == '0' {
		digits = digits[:len(digits)-1]
		exp++
	}
	if len(digits) == 0 {
		return "0", true
	}
	sign := "+"
	if neg {
		sign = "-"
	}
	return sign + string(digits) + "e" + strconv.Itoa(exp), true
}
