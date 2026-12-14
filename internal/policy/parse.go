package policy

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Parse decodes a policy document strictly from YAML or JSON (JSON is read
// as YAML 1.2, of which it is a subset, so both give the same struct). It
// reports, with a JSON pointer each: a document over 1 MiB, syntax errors,
// values of the wrong type, duplicate keys and unknown fields (FR-003).
// Semantic rules (version, features, slugs, limits) are Validate's; Load
// runs both. On any issue the document is nil.
func Parse(data []byte) (*Document, []Issue) {
	if len(data) > MaxDocumentBytes {
		return nil, []Issue{{Path: "", Code: CodeTooLarge, Message: fmt.Sprintf("the document is %d bytes; at most %d (1 MiB) are allowed", len(data), MaxDocumentBytes)}}
	}
	data, ok := fromUTF16(data)
	if !ok || !utf8.Valid(data) {
		return nil, []Issue{{Path: "", Code: CodeInvalidSyntax, Message: "the document is not valid UTF-8"}}
	}
	data = jsonForYAML(data)
	var root yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&root); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, []Issue{{Path: "", Code: CodeInvalidSyntax, Message: "the document is empty"}}
		}
		return nil, []Issue{{Path: "", Code: CodeInvalidSyntax, Message: "not valid YAML or JSON: " + err.Error()}}
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, []Issue{{Path: "", Code: CodeInvalidSyntax, Message: "the file must hold exactly one YAML document"}}
	}
	if root.Kind != yaml.DocumentNode || len(root.Content) != 1 {
		return nil, []Issue{{Path: "", Code: CodeInvalidSyntax, Message: "the document is empty"}}
	}
	if issue, ok := checkNodeBudget(root.Content[0]); !ok {
		return nil, []Issue{issue}
	}
	var issues []Issue
	walkNode(root.Content[0], reflect.TypeOf(Document{}), "", &issues)
	if len(issues) > 0 {
		return nil, issues
	}

	var doc Document
	strict := yaml.NewDecoder(bytes.NewReader(data))
	strict.KnownFields(true)
	if err := strict.Decode(&doc); err != nil {
		// walkNode checks every shape the decoder does; this is a backstop.
		return nil, []Issue{{Path: "", Code: CodeInvalidType, Message: err.Error()}}
	}
	normalize(&doc)
	return &doc, nil
}

// jsonForYAML re-escapes the string literals of a JSON document in the
// form the YAML reader takes the same way. yaml.v3 refuses two escapes JSON
// allows (`\/` and UTF-16 surrogate pairs such as `\ud83d\ude80`), and it
// folds a raw U+0085, U+2028 or U+2029 inside a string into a space. Each
// literal with a backslash or a non-ASCII byte is decoded by encoding/json
// and written back with ASCII escapes for everything YAML could read
// differently. It touches only valid JSON, where every string is
// double-quoted and on one line, so line numbers are kept.
func jsonForYAML(data []byte) []byte {
	if !json.Valid(data) {
		return data
	}
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); {
		if data[i] != '"' {
			out = append(out, data[i])
			i++
			continue
		}
		j := i + 1
		rewrite := false
		for ; j < len(data) && data[j] != '"'; j++ {
			switch {
			case data[j] == '\\':
				rewrite = true
				j++
			case data[j] >= 0x80:
				rewrite = true
			}
		}
		lit := data[i : j+1]
		i = j + 1
		var str string
		if !rewrite || json.Unmarshal(lit, &str) != nil {
			out = append(out, lit...)
			continue
		}
		out = append(out, yamlSafeQuote(str)...)
	}
	return out
}

// yamlSafeQuote writes s as a double-quoted string both JSON and YAML read
// back as s: printable ASCII as is, every other rune as \uXXXX (a UTF-16
// pair above the BMP is written as \UXXXXXXXX, which YAML takes).
func yamlSafeQuote(s string) []byte {
	var b bytes.Buffer
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r >= 0x20 && r < 0x7f:
			b.WriteRune(r)
		case r > 0xffff:
			fmt.Fprintf(&b, "\\U%08x", r)
		default:
			fmt.Fprintf(&b, "\\u%04x", r)
		}
	}
	b.WriteByte('"')
	return b.Bytes()
}

// fromUTF16 converts a document that starts with a UTF-16 byte-order mark
// (Windows PowerShell 5.1 writes redirected output that way) to UTF-8. Any
// other input is returned unchanged. ok is false for malformed UTF-16.
func fromUTF16(data []byte) ([]byte, bool) {
	if len(data) < 2 {
		return data, true
	}
	var order binary.ByteOrder
	switch {
	case data[0] == 0xFF && data[1] == 0xFE:
		order = binary.LittleEndian
	case data[0] == 0xFE && data[1] == 0xFF:
		order = binary.BigEndian
	default:
		return data, true
	}
	body := data[2:]
	if len(body)%2 != 0 {
		return nil, false
	}
	units := make([]uint16, len(body)/2)
	for i := range units {
		units[i] = order.Uint16(body[2*i:])
	}
	// Refuse unpaired surrogates (utf16.Decode would turn them into U+FFFD,
	// which a document may also hold on purpose).
	for i := 0; i < len(units); i++ {
		switch u := units[i]; {
		case u >= 0xD800 && u < 0xDC00:
			if i+1 >= len(units) || units[i+1] < 0xDC00 || units[i+1] > 0xDFFF {
				return nil, false
			}
			i++
		case u >= 0xDC00 && u <= 0xDFFF:
			return nil, false
		}
	}
	return []byte(string(utf16.Decode(units))), true
}

// Load parses and validates a document: the one entry point for file load,
// REST, CLI, the MCP tool and the Web UI (FR-003).
func Load(data []byte, env *Env) (*Document, []Issue, []Issue) {
	doc, issues := Parse(data)
	if len(issues) > 0 {
		return nil, issues, nil
	}
	errs, warns := Validate(doc, env)
	return doc, errs, warns
}

// normalize gives the decoded document the in-memory shape every other
// function expects: a non-nil profile map and a non-nil server list (both
// encode as {} / [] either way, so this changes no meaning).
func normalize(doc *Document) {
	if doc.Profiles == nil {
		doc.Profiles = map[string]Profile{}
	}
	for name, p := range doc.Profiles {
		if p.Servers == nil {
			p.Servers = []string{}
			doc.Profiles[name] = p
		}
	}
}

// pointerToken escapes one JSON pointer reference token (RFC 6901).
func pointerToken(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

func ptr(base string, tokens ...any) string {
	var b strings.Builder
	b.WriteString(base)
	for _, t := range tokens {
		b.WriteByte('/')
		switch v := t.(type) {
		case int:
			b.WriteString(strconv.Itoa(v))
		case string:
			b.WriteString(pointerToken(v))
		}
	}
	return b.String()
}

var (
	tMatcher = reflect.TypeOf(Matcher{})
	tRule    = reflect.TypeOf(Rule{})
)

// maxNodes bounds the parsed tree. A 1 MiB document holds far fewer nodes
// than this; the bound only stops pathological inputs before the walk.
const maxNodes = 1 << 20

// checkNodeBudget refuses YAML anchors and aliases (an alias re-reads a
// subtree, so a small document could expand without bound in the walk and
// in the decoder) and trees over maxNodes nodes. Policy documents have no
// use for them: every rule and binding is written out.
func checkNodeBudget(root *yaml.Node) (Issue, bool) {
	stack := []*yaml.Node{root}
	count := 0
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		count++
		if count > maxNodes {
			return Issue{Path: "", Code: CodeTooLarge, Message: fmt.Sprintf("the document has more than %d nodes", maxNodes)}, false
		}
		if n.Kind == yaml.AliasNode || n.Anchor != "" {
			return Issue{Path: "", Code: CodeInvalidSyntax, Message: fmt.Sprintf("line %d: YAML anchors and aliases (&name, *name) are not supported in a policy document", n.Line)}, false
		}
		stack = append(stack, n.Content...)
	}
	return Issue{}, true
}

func isNull(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null"
}

// emptyCondition reports an empty or null `when` string or `args` mapping: written
// out, they would read as a condition while meaning none, and an empty value
// would slip past the feature gate (FR-004).
func emptyCondition(key string, v *yaml.Node) bool {
	switch key {
	case "when":
		return isNull(v) || (v.Kind == yaml.ScalarNode && v.ShortTag() == "!!str" && strings.TrimSpace(v.Value) == "")
	case "args":
		return isNull(v) || (v.Kind == yaml.MappingNode && len(v.Content) == 0)
	}
	return false
}

// yamlFields maps a struct's yaml keys to field types.
func yamlFields(rt reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if !f.IsExported() {
			continue
		}
		if k := strings.Split(f.Tag.Get("yaml"), ",")[0]; k != "" && k != "-" {
			out[k] = f.Type
		}
	}
	return out
}

func typeIssue(path, want string, n *yaml.Node) Issue {
	got := n.ShortTag()
	switch n.Kind {
	case yaml.MappingNode:
		got = "a mapping"
	case yaml.SequenceNode:
		got = "a list"
	}
	return Issue{Path: path, Code: CodeInvalidType, Message: fmt.Sprintf("must be %s (line %d has %s)", want, n.Line, got)}
}

// walkNode checks node n against Go type rt the way the strict decoder will,
// but reports every problem with its JSON pointer.
func walkNode(n *yaml.Node, rt reflect.Type, path string, issues *[]Issue) {
	if n == nil {
		return
	}
	// An explicit null is the field left out, for the kinds whose zero
	// value means "absent" (servers: null is servers: []).
	if isNull(n) && (rt.Kind() == reflect.Pointer || rt.Kind() == reflect.Slice || rt.Kind() == reflect.Map) {
		return
	}
	if rt == tMatcher {
		walkMatcher(n, path, issues)
		return
	}
	switch rt.Kind() {
	case reflect.Pointer:
		walkNode(n, rt.Elem(), path, issues)
	case reflect.Struct:
		if n.Kind != yaml.MappingNode {
			*issues = append(*issues, typeIssue(path, "a mapping", n))
			return
		}
		fields := yamlFields(rt)
		walkMapping(n, path, issues, func(key string, v *yaml.Node, p string) {
			ft, ok := fields[key]
			if !ok {
				*issues = append(*issues, Issue{Path: p, Code: CodeUnknownField, Message: fmt.Sprintf("unknown field %q (line %d)", key, v.Line)})
				return
			}
			if rt == tRule && emptyCondition(key, v) {
				*issues = append(*issues, Issue{Path: p, Code: CodeInvalidValue, Message: fmt.Sprintf("%s must not be empty (line %d): leave the key out for a rule without conditions", key, v.Line)})
				return
			}
			walkNode(v, ft, p, issues)
		})
	case reflect.Map:
		if n.Kind != yaml.MappingNode {
			*issues = append(*issues, typeIssue(path, "a mapping", n))
			return
		}
		walkMapping(n, path, issues, func(_ string, v *yaml.Node, p string) {
			walkNode(v, rt.Elem(), p, issues)
		})
	case reflect.Slice:
		if n.Kind != yaml.SequenceNode {
			*issues = append(*issues, typeIssue(path, "a list", n))
			return
		}
		for i, item := range n.Content {
			walkNode(item, rt.Elem(), ptr(path, i), issues)
		}
	case reflect.String:
		if n.Kind != yaml.ScalarNode || (n.ShortTag() != "!!str" && n.ShortTag() != "!!timestamp") {
			*issues = append(*issues, typeIssue(path, "a string", n))
		}
	case reflect.Bool:
		if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!bool" {
			*issues = append(*issues, typeIssue(path, "a boolean", n))
		}
	case reflect.Int:
		if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!int" {
			*issues = append(*issues, typeIssue(path, "an integer", n))
			return
		}
		var v int
		if err := n.Decode(&v); err != nil {
			*issues = append(*issues, typeIssue(path, "an integer in range", n))
		}
	default:
		*issues = append(*issues, Issue{Path: path, Code: CodeInvalidType, Message: "unsupported type " + rt.String()})
	}
}

// walkMapping visits the pairs of mapping n, reporting non-string and
// duplicate keys.
func walkMapping(n *yaml.Node, path string, issues *[]Issue, visit func(key string, v *yaml.Node, p string)) {
	seen := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i]
		if k.Kind != yaml.ScalarNode || (k.ShortTag() != "!!str") || k.Value == "<<" {
			*issues = append(*issues, Issue{Path: path, Code: CodeInvalidType, Message: fmt.Sprintf("line %d: a key must be a plain string", k.Line)})
			continue
		}
		p := ptr(path, k.Value)
		if seen[k.Value] {
			*issues = append(*issues, Issue{Path: p, Code: CodeDuplicateKey, Message: fmt.Sprintf("key %q is given twice (line %d)", k.Value, k.Line)})
			continue
		}
		seen[k.Value] = true
		visit(k.Value, n.Content[i+1], p)
	}
}

func walkMatcher(n *yaml.Node, path string, issues *[]Issue) {
	if n.Kind != yaml.MappingNode {
		*issues = append(*issues, Issue{Path: path, Code: CodeInvalidMatcher, Message: fmt.Sprintf("a matcher must be a mapping such as {equals: value} (line %d)", n.Line)})
		return
	}
	scratch := reflect.ValueOf(&Matcher{}).Elem()
	walkMapping(n, path, issues, func(key string, v *yaml.Node, p string) {
		idx, ok := matcherField[key]
		if !ok {
			*issues = append(*issues, Issue{Path: p, Code: CodeUnknownField, Message: fmt.Sprintf("unknown matcher kind %q (line %d); known kinds: %s", key, v.Line, strings.Join(MatcherKinds(), ", "))})
			return
		}
		if err := decodeMatcherValue(scratch.Field(idx), v); err != nil {
			*issues = append(*issues, Issue{Path: p, Code: CodeInvalidMatcher, Message: fmt.Sprintf("%s %s (line %d)", key, err.Error(), v.Line)})
		}
	})
}
