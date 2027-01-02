// Package toollisting validates and caps the tool listing fields beyond the
// contract (Spec 137): top-level title, icons, _meta, defer_loading and
// execution.taskSupport. It is a stdlib-only leaf so every rule can be tested
// without a client; discovery (internal/upstream/core) converts the wire
// types into the inputs here.
//
// Everything in this package is upstream-controlled text or data. Nothing is
// fetched, nothing is interpreted as an image, and a dropped value is never
// kept: only its reason (and, for an invalid title, a bounded escaped preview).
package toollisting

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Caps (spec FR-002 - FR-004a, Assumption 6).
const (
	MaxTitleRunes          = 256
	MaxPreviewRunes        = 64
	MaxIcons               = 8
	MaxIconDropRecords     = 8
	MaxIconSizes           = 8
	MaxIconDimension       = 4096
	MaxHTTPSIconSrcBytes   = 2048
	MaxDataURIIconSrcBytes = 32 * 1024
	MaxToolIconSrcBytes    = 64 * 1024
	MaxMetaBytes           = 16 * 1024
	MaxServerExtrasBytes   = 2 * 1024 * 1024
)

// Reasons. Title reasons (FR-002), icon drop reasons (FR-003, FR-004a) and
// _meta drop reasons (FR-004, FR-004a).
const (
	ReasonControlChar = "control_char"
	ReasonBidiControl = "bidi_control"
	ReasonTooLong     = "too_long"

	ReasonScheme       = "scheme"
	ReasonBadDataURI   = "bad_data_uri"
	ReasonMIME         = "mime"
	ReasonMIMEMismatch = "mime_mismatch"
	ReasonSizes        = "sizes"
	ReasonTheme        = "theme"
	ReasonCount        = "count"
	ReasonToolBudget   = "tool_budget"
	ReasonServerBudget = "server_budget"

	ReasonTooLarge = "too_large"
)

// TaskSupportUnknown is stored for any execution.taskSupport value other than
// the three the protocol defines (FR-005).
const TaskSupportUnknown = "unknown"

// OwnedMetaKeys is the single list of tool _meta keys mcpproxy writes itself
// (FR-024): the internal direct-surface identity stamp and the Claude Code
// result-size hint. An upstream value under one of them is never forwarded.
// internal/server has a test that every key it writes on a tool is listed.
var OwnedMetaKeys = []string{
	"app.mcpproxy/direct-tool-identity",
	"anthropic/maxResultSizeChars",
}

// IsOwnedMetaKey reports whether key is in OwnedMetaKeys.
func IsOwnedMetaKey(key string) bool {
	for _, k := range OwnedMetaKeys {
		if k == key {
			return true
		}
	}
	return false
}

// InvalidTitle records why a title was refused, plus a preview of at most
// MaxPreviewRunes characters with every control and bidi character escaped as
// \u{XXXX}. The raw value is never kept.
type InvalidTitle struct {
	Reason  string `json:"reason"`
	Preview string `json:"preview"`
}

// Icon is one retained icon (FR-003).
type Icon struct {
	Src      string   `json:"src"`
	MIMEType string   `json:"mime_type,omitempty"`
	Sizes    []string `json:"sizes,omitempty"`
	Theme    string   `json:"theme,omitempty"`
}

// IconDrop is one bounded drop record: the icon's index in the upstream
// array and the reason. The dropped src is never stored.
type IconDrop struct {
	Index  int    `json:"index"`
	Reason string `json:"reason"`
}

// IconsDropped is the bounded drop diagnostic: at most MaxIconDropRecords
// items (the first drops, in order) plus the exact total.
type IconsDropped struct {
	Count int        `json:"count"`
	Items []IconDrop `json:"items,omitempty"`
}

func (d *IconsDropped) add(index int, reason string) {
	d.Count++
	if len(d.Items) < MaxIconDropRecords {
		d.Items = append(d.Items, IconDrop{Index: index, Reason: reason})
	}
}

// Extras is everything captured beyond the contract. It is stored on
// config.ToolMetadata (JSON "listing") and stateview.ToolInfo. No JSON
// methods: they would promote to an embedder.
type Extras struct {
	// Title is the valid, normalised top-level title ("" = absent or invalid).
	Title string `json:"title,omitempty"`
	// TitleInvalid / AnnotationsTitleInvalid are set when the live value
	// failed FR-002; the value itself is not kept.
	TitleInvalid            *InvalidTitle `json:"title_invalid,omitempty"`
	AnnotationsTitleInvalid *InvalidTitle `json:"annotations_title_invalid,omitempty"`
	Icons                   []Icon        `json:"icons,omitempty"`
	IconsDropped            *IconsDropped `json:"icons_dropped,omitempty"`
	// Meta is the canonical JSON object of the upstream _meta minus
	// progressToken (FR-004).
	Meta         json.RawMessage `json:"meta,omitempty"`
	MetaDropped  string          `json:"meta_dropped,omitempty"`
	DeferLoading bool            `json:"defer_loading,omitempty"`
	TaskSupport  string          `json:"task_support,omitempty"`

	// iconIndex[i] is the upstream index of Icons[i], set by CaptureIcons,
	// so a later server_budget drop records the upstream position.
	iconIndex []int
}

// CaptureIcons validates in (ValidateIcons) and stores the result on e,
// remembering each kept icon's upstream index.
func (e *Extras) CaptureIcons(in []Icon) {
	e.Icons, e.IconsDropped, e.iconIndex = validateIcons(in)
}

// IsZero reports whether nothing was captured (nil-safe).
func (e *Extras) IsZero() bool {
	return e == nil || (e.Title == "" && e.TitleInvalid == nil && e.AnnotationsTitleInvalid == nil &&
		len(e.Icons) == 0 && e.IconsDropped == nil && len(e.Meta) == 0 && e.MetaDropped == "" &&
		!e.DeferLoading && e.TaskSupport == "")
}

// ---- titles (FR-002) -------------------------------------------------------

func isControl(r rune) bool {
	return unicode.Is(unicode.Cc, r) || r == '\u2028' || r == '\u2029'
}

func isBidi(r rune) bool {
	switch {
	case r >= '\u202A' && r <= '\u202E', r >= '\u2066' && r <= '\u2069':
		return true
	case r == '\u200E', r == '\u200F', r == '\u061C':
		return true
	}
	return false
}

// NormalizeTitle applies FR-002 to a raw upstream title, in order: (1) any
// control (Cc, U+2028, U+2029) or bidi control anywhere makes it invalid, the
// first offending character deciding the reason; (2) leading and trailing
// U+0020 are removed; (3) empty, or equal to the raw tool name, is absent;
// (4) more than MaxTitleRunes characters is invalid. Exactly one of the
// results is non-zero, or neither (absent).
func NormalizeTitle(raw, toolName string) (string, *InvalidTitle) {
	for _, r := range raw {
		if isControl(r) {
			return "", &InvalidTitle{Reason: ReasonControlChar, Preview: titlePreview(raw)}
		}
		if isBidi(r) {
			return "", &InvalidTitle{Reason: ReasonBidiControl, Preview: titlePreview(raw)}
		}
	}
	title := strings.Trim(raw, " ")
	if title == "" || title == toolName {
		return "", nil
	}
	if utf8.RuneCountInString(title) > MaxTitleRunes {
		return "", &InvalidTitle{Reason: ReasonTooLong, Preview: titlePreview(title)}
	}
	return title, nil
}

// titlePreview returns at most MaxPreviewRunes characters of s, each control
// or bidi character written as \u{XXXX}. An escape is never cut.
func titlePreview(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		piece := string(r)
		if isControl(r) || isBidi(r) {
			piece = fmt.Sprintf(`\u{%04X}`, r)
		}
		pr := utf8.RuneCountInString(piece)
		if n+pr > MaxPreviewRunes {
			break
		}
		b.WriteString(piece)
		n += pr
	}
	return b.String()
}

// ---- icons (FR-003) --------------------------------------------------------

var allowedIconMIME = map[string]bool{
	"image/png":     true,
	"image/jpeg":    true,
	"image/gif":     true,
	"image/webp":    true,
	"image/svg+xml": true,
}

// ValidateIcons applies FR-003 in upstream order. Each icon is checked (src,
// then mimeType, sizes, theme); once MaxIcons are kept every later icon is
// dropped as "count", and an icon that would take the per-tool src total
// over MaxToolIconSrcBytes is dropped as "tool_budget" (an exact fit is kept;
// a later, smaller icon that still fits is kept). Returns nil, nil for no
// icons.
func ValidateIcons(in []Icon) ([]Icon, *IconsDropped) {
	kept, dropped, _ := validateIcons(in)
	return kept, dropped
}

func validateIcons(in []Icon) ([]Icon, *IconsDropped, []int) {
	if len(in) == 0 {
		return nil, nil, nil
	}
	var kept []Icon
	var keptIndex []int
	dropped := &IconsDropped{}
	srcBytes := 0
	for i, ic := range in {
		if len(kept) >= MaxIcons {
			dropped.add(i, ReasonCount)
			continue
		}
		if reason := iconReason(ic); reason != "" {
			dropped.add(i, reason)
			continue
		}
		// FR-003 caps the per-tool total: an icon that does not fit is
		// dropped, a later one that still fits is kept.
		if srcBytes+len(ic.Src) > MaxToolIconSrcBytes {
			dropped.add(i, ReasonToolBudget)
			continue
		}
		srcBytes += len(ic.Src)
		keptIndex = append(keptIndex, i)
		kept = append(kept, Icon{
			Src:      ic.Src,
			MIMEType: ic.MIMEType,
			Sizes:    append([]string(nil), ic.Sizes...),
			Theme:    ic.Theme,
		})
	}
	if dropped.Count == 0 {
		dropped = nil
	}
	return kept, dropped, keptIndex
}

func iconReason(ic Icon) string {
	dataType, reason := iconSrcReason(ic.Src)
	if reason != "" {
		return reason
	}
	if ic.MIMEType != "" {
		if !allowedIconMIME[ic.MIMEType] {
			return ReasonMIME
		}
		if dataType != "" && ic.MIMEType != dataType {
			return ReasonMIMEMismatch
		}
	}
	if len(ic.Sizes) > MaxIconSizes {
		return ReasonSizes
	}
	for _, s := range ic.Sizes {
		if !validIconSize(s) {
			return ReasonSizes
		}
	}
	switch ic.Theme {
	case "", "light", "dark":
	default:
		return ReasonTheme
	}
	return ""
}

// iconSrcReason checks src and, for a data URI, returns its media type.
func iconSrcReason(src string) (dataType, reason string) {
	if len(src) >= 5 && strings.EqualFold(src[:5], "data:") {
		return dataURIReason(src)
	}
	u, err := url.Parse(src)
	if err != nil || u.Scheme != "https" || !validURIChars(src) {
		return "", ReasonScheme
	}
	if len(src) > MaxHTTPSIconSrcBytes {
		return "", ReasonTooLong
	}
	if u.Opaque != "" || u.User != nil || !validIconAuthority(u) {
		return "", ReasonScheme
	}
	return "", ""
}

// validURIChars reports whether s uses only the characters RFC 3986 allows
// in a URI (no space, quote, angle bracket, backslash, caret, backtick,
// brace or pipe; no control or non-ASCII byte) and every '%' starts a valid
// two-hex-digit escape. net/url leaves the path, query and fragment largely
// unchecked. Raw non-ASCII is refused on purpose, not percent-encoded on the
// upstream's behalf: it is how bidi and invisible characters would enter a
// stored URL, and a valid URI spells "é" as "%C3%A9".
func validURIChars(s string) bool {
	// '#' only as the one fragment delimiter; '[' and ']' only around an IPv6
	// host, i.e. inside the authority.
	if strings.Count(s, "#") > 1 {
		return false
	}
	authEnd := len(s)
	if len(s) >= len("https://") && strings.EqualFold(s[:len("https://")], "https://") {
		rest := s[len("https://"):]
		if j := strings.IndexAny(rest, "/?#"); j >= 0 {
			authEnd = len("https://") + j
		}
		if strings.ContainsAny(s[authEnd:], "[]") {
			return false
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= ' ' || c >= 0x7f || strings.IndexByte("\"<>\\^`{|}", c) >= 0 {
			return false
		}
		if c == '%' {
			if i+2 >= len(s) || !isHex(s[i+1]) || !isHex(s[i+2]) {
				return false
			}
		}
	}
	return true
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// validIconAuthority is a positive rule for the https authority, because
// net/url accepts malformed ones (an unbracketed IPv6 address parses as host
// plus port, a bracketed host is not checked): the host is either an ASCII
// host name (letters, digits, '-', '.', '_'; an IDN must be in punycode) or a
// bracketed IPv6 literal without a zone, and the port, when present, is
// 1-65535.
func validIconAuthority(u *url.URL) bool {
	host := u.Hostname()
	if host == "" {
		return false
	}
	if strings.HasPrefix(u.Host, "[") {
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return false
		}
	} else {
		for i := 0; i < len(host); i++ {
			c := host[i]
			switch {
			case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '.', c == '_':
			default:
				return false
			}
		}
	}
	if port := u.Port(); port != "" {
		n := 0
		for i := 0; i < len(port); i++ {
			if port[i] < '0' || port[i] > '9' {
				return false
			}
			n = n*10 + int(port[i]-'0')
			if n > 65535 {
				return false
			}
		}
		if n < 1 || n > 65535 {
			return false
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return false // "host:" with an empty port
	}
	return true
}

func dataURIReason(src string) (string, string) {
	if len(src) > MaxDataURIIconSrcBytes {
		return "", ReasonTooLong
	}
	rest := src[len("data:"):]
	sep := strings.Index(rest, ";base64,")
	if sep < 0 {
		return "", ReasonBadDataURI
	}
	mediaType, payload := rest[:sep], rest[sep+len(";base64,"):]
	if !allowedIconMIME[mediaType] {
		return "", ReasonMIME
	}
	if !validStdBase64(payload) {
		return "", ReasonBadDataURI
	}
	return mediaType, ""
}

// validStdBase64 decodes the whole payload with the standard, padded
// alphabet. The decoder silently skips CR and LF, so any byte outside the
// alphabet is refused first. The decoded bytes are discarded.
func validStdBase64(payload string) bool {
	if payload == "" {
		return false
	}
	for i := 0; i < len(payload); i++ {
		if !isStdBase64Byte(payload[i]) {
			return false
		}
	}
	buf := make([]byte, base64.StdEncoding.DecodedLen(len(payload)))
	_, err := base64.StdEncoding.Strict().Decode(buf, []byte(payload))
	return err == nil
}

func isStdBase64Byte(c byte) bool {
	switch {
	case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		return true
	}
	return c == '+' || c == '/' || c == '='
}

func validIconSize(s string) bool {
	if s == "any" {
		return true
	}
	w, h, ok := strings.Cut(s, "x")
	return ok && validDimension(w) && validDimension(h)
}

func validDimension(s string) bool {
	if s == "" || len(s) > 4 || s[0] == '0' {
		return false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
		n = n*10 + int(s[i]-'0')
	}
	return n >= 1 && n <= MaxIconDimension
}

// ---- _meta (FR-004) --------------------------------------------------------

// CapMeta returns the canonical JSON object of fields minus progressToken, or
// the reason it is not stored. An empty result (nil, "") means no _meta. The
// input is not modified. Canonical = encoding/json, which sorts map keys at
// every level.
func CapMeta(fields map[string]any) (json.RawMessage, string) {
	if len(fields) == 0 {
		return nil, ""
	}
	clean := make(map[string]any, len(fields))
	for k, v := range fields {
		if k == "progressToken" {
			continue
		}
		clean[k] = v
	}
	if len(clean) == 0 {
		return nil, ""
	}
	raw, err := canonicalJSON(clean)
	if err != nil {
		// A value mcp-go decoded from JSON always re-encodes; anything else
		// is not stored.
		return nil, ReasonTooLarge
	}
	if len(raw) > MaxMetaBytes {
		return nil, ReasonTooLarge
	}
	return json.RawMessage(append([]byte(nil), raw...)), ""
}

// ---- execution.taskSupport (FR-005) --------------------------------------

// NormalizeTaskSupport maps a wire taskSupport to its stored value: "" stays
// absent, the three protocol values are kept, anything else is "unknown".
func NormalizeTaskSupport(v string) string {
	switch v {
	case "":
		return ""
	case "forbidden", "optional", "required":
		return v
	}
	return TaskSupportUnknown
}

// ---- per-server budget (FR-004a) ----------------------------------------

// extrasBudgetBytes is the canonical JSON size of a tool's retained icons
// array plus its retained _meta object.
func extrasBudgetBytes(e *Extras) int {
	n := len(e.Meta)
	if len(e.Icons) > 0 {
		b, err := canonicalJSON(e.Icons)
		if err != nil {
			return MaxServerExtrasBytes + 1
		}
		n += len(b)
	}
	return n
}

// canonicalJSON is the one serialisation the caps count: encoding/json with
// sorted map keys and no HTML escaping, without the trailing newline.
func canonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// ApplyServerBudget enforces FR-004a over one server's discovery, in upstream
// order: the first tool whose retained icons and _meta would exceed the
// remaining budget loses both (reason server_budget), and so does every later
// tool; an exact fit is kept. Titles, defer_loading and task_support are not
// touched. nil entries are skipped.
func ApplyServerBudget(tools []*Extras) {
	remaining := MaxServerExtrasBytes
	exceeded := false
	for _, e := range tools {
		if e == nil || (len(e.Icons) == 0 && len(e.Meta) == 0) {
			continue
		}
		if !exceeded {
			size := extrasBudgetBytes(e)
			if size <= remaining {
				remaining -= size
				continue
			}
			exceeded = true
		}
		dropForServerBudget(e)
	}
}

func dropForServerBudget(e *Extras) {
	if len(e.Icons) > 0 {
		if e.IconsDropped == nil {
			e.IconsDropped = &IconsDropped{}
		}
		for i := range e.Icons {
			// The upstream index when CaptureIcons recorded it, else the
			// position among the retained icons.
			idx := i
			if len(e.iconIndex) == len(e.Icons) {
				idx = e.iconIndex[i]
			}
			e.IconsDropped.add(idx, ReasonServerBudget)
		}
		e.Icons, e.iconIndex = nil, nil
	}
	if len(e.Meta) > 0 {
		e.Meta = nil
		e.MetaDropped = ReasonServerBudget
	}
}

// ---- digest (FR-006a) ----------------------------------------------------

// digestView is every stored extra except titles and title diagnostics.
type digestView struct {
	Icons        []Icon          `json:"icons,omitempty"`
	IconsDropped *IconsDropped   `json:"icons_dropped,omitempty"`
	Meta         json.RawMessage `json:"meta,omitempty"`
	MetaDropped  string          `json:"meta_dropped,omitempty"`
	DeferLoading bool            `json:"defer_loading,omitempty"`
	TaskSupport  string          `json:"task_support,omitempty"`
}

// ExtrasWithoutTitles is e as the search index may keep it: every extra except
// titles and title diagnostics, whose only authority is the approval record
// (FR-015a). It is nil when nothing else was captured, i.e. when ListingDigest
// is "". The result shares e's slices.
func ExtrasWithoutTitles(e *Extras) *Extras {
	if e == nil {
		return nil
	}
	c := *e
	c.Title, c.TitleInvalid, c.AnnotationsTitleInvalid, c.iconIndex = "", nil, nil, nil
	if c.IsZero() {
		return nil
	}
	return &c
}

// ListingDigest is the SHA-256 (hex) of the canonical JSON of every stored
// extra except titles and title diagnostics, including the icon and _meta
// drop diagnostics; "" when there are none. It is for index change detection
// only and never part of the tool identity or approval hash (FR-006, FR-011).
func ListingDigest(e *Extras) string {
	if e == nil {
		return ""
	}
	v := digestView{Icons: e.Icons, IconsDropped: e.IconsDropped, Meta: e.Meta, MetaDropped: e.MetaDropped, DeferLoading: e.DeferLoading, TaskSupport: e.TaskSupport}
	if len(v.Icons) == 0 && v.IconsDropped == nil && len(v.Meta) == 0 && v.MetaDropped == "" && !v.DeferLoading && v.TaskSupport == "" {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
