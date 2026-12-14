package policy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"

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

var tMatcher = reflect.TypeOf(Matcher{})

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
	n = resolveAlias(n)
	if n == nil {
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
		k := resolveAlias(n.Content[i])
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
