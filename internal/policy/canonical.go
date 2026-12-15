package policy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// hashDomain separates the policy content hash from every other SHA-256 in
// the product (research R4).
const hashDomain = "mcpproxy/policy/v1\x00"

// HashPrefix marks a policy content hash.
const HashPrefix = "pr1-"

// clone deep-copies a document through its JSON form (lossless: every field
// round-trips through encoding/json, including null operands and the
// pointer-to-empty-list fields).
func clone(doc *Document) (*Document, error) {
	// A pointer to a nil list means "present and empty"; encoding/json would
	// write it as null and lose that, so make those lists non-nil first.
	if doc == nil {
		doc = &Document{}
	}
	src := *doc
	if doc.Profiles != nil {
		src.Profiles = make(map[string]Profile, len(doc.Profiles))
		for name, p := range doc.Profiles {
			if p.Rules != nil && *p.Rules == nil {
				p.Rules = &[]Rule{}
			}
			if p.SwitchableTo != nil && *p.SwitchableTo == nil {
				p.SwitchableTo = &[]string{}
			}
			src.Profiles[name] = p
		}
	}
	b, err := json.Marshal(&src)
	if err != nil {
		return nil, err
	}
	// encoding/json writes U+0085 (NEL) raw, and the matcher decoder reads
	// JSON through YAML, which folds a raw NEL in a quoted string into a
	// space: escape it, so the copy (and the hash) keep the value. Inside
	// JSON a raw NEL can only occur in a string, so this is exact. (U+2028
	// and U+2029 are already escaped by encoding/json.)
	b = bytes.ReplaceAll(b, []byte("\xc2\x85"), []byte(`\u0085`))
	var out Document
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	normalize(&out)
	return &out, nil
}

func sortedUnique(in []string) []string {
	if in == nil {
		return nil
	}
	out := append([]string{}, in...)
	sort.Strings(out)
	n := 0
	for i, s := range out {
		if i == 0 || s != out[n-1] {
			out[n] = s
			n++
		}
	}
	return out[:n]
}

func scalarKey(s Scalar) string {
	b, _ := json.Marshal(s.Value)
	return string(b)
}

func sortedUniqueScalars(in []Scalar) []Scalar {
	if in == nil {
		return nil
	}
	out := append([]Scalar{}, in...)
	sort.SliceStable(out, func(i, j int) bool { return scalarKey(out[i]) < scalarKey(out[j]) })
	n := 0
	for i, s := range out {
		if i == 0 || scalarKey(s) != scalarKey(out[n-1]) {
			out[n] = s
			n++
		}
	}
	return out[:n]
}

// Canonicalize returns a copy of doc in canonical order: set-like lists
// (requires, servers, switchable_to, rule tools, one_of, not_one_of,
// subset_of, path_prefix) sorted and de-duplicated, rules sorted by id,
// bindings sorted by subject key, and empty optional blocks dropped. None of
// these changes a decision (FR-012), so equal canonical forms mean equal
// policies.
func Canonicalize(doc *Document) (*Document, error) {
	c, err := clone(doc)
	if err != nil {
		return nil, err
	}
	c.Requires = sortedUnique(c.Requires)
	if len(c.Requires) == 0 {
		c.Requires = nil
	}
	for name, p := range c.Profiles {
		p.Servers = sortedUnique(p.Servers)
		if p.SwitchableTo != nil {
			st := sortedUnique(*p.SwitchableTo)
			if st == nil {
				st = []string{}
			}
			p.SwitchableTo = &st
		}
		if len(p.Classify) == 0 {
			p.Classify = nil
		}
		if cp := p.Capabilities; cp != nil && cp.CodeExecution == nil && cp.ManagementTools == nil && cp.Policy == "" {
			p.Capabilities = nil
		}
		if p.Rules != nil {
			rules := *p.Rules
			for i := range rules {
				r := &rules[i]
				r.Tools = sortedUnique(r.Tools)
				if len(r.Tools) == 0 {
					r.Tools = nil
				}
				if len(r.Args) == 0 {
					r.Args = nil
				}
				for k, m := range r.Args {
					m.OneOf = sortedUniqueScalars(m.OneOf)
					m.NotOneOf = sortedUniqueScalars(m.NotOneOf)
					m.SubsetOf = sortedUniqueScalars(m.SubsetOf)
					m.PathPrefix = sortedUnique(m.PathPrefix)
					r.Args[k] = m
				}
			}
			sort.SliceStable(rules, func(i, j int) bool { return rules[i].ID < rules[j].ID })
			p.Rules = &rules
		}
		c.Profiles[name] = p
	}
	sort.SliceStable(c.Bindings, func(i, j int) bool {
		a, b := c.Bindings[i], c.Bindings[j]
		if a.Subject.Key() != b.Subject.Key() {
			return a.Subject.Key() < b.Subject.Key()
		}
		if a.Profile != b.Profile {
			return a.Profile < b.Profile
		}
		return a.Mode < b.Mode
	})
	if len(c.Bindings) == 0 {
		c.Bindings = nil
	}
	return c, nil
}

// CanonicalJSON is encoding/json of the canonical form (maps are emitted with
// sorted keys).
func CanonicalJSON(doc *Document) ([]byte, error) {
	c, err := Canonicalize(doc)
	if err != nil {
		return nil, err
	}
	return json.Marshal(c)
}

// Hash returns the content hash "pr1-" + hex SHA-256 of the domain prefix
// and the canonical JSON (research R4). Reordering never changes it; any
// semantic change does.
func Hash(doc *Document) (string, error) {
	b, err := CanonicalJSON(doc)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte(hashDomain))
	h.Write(b)
	return HashPrefix + hex.EncodeToString(h.Sum(nil)), nil
}

// CanonicalYAML is the file form an API write produces: the structs in
// declared field order, profiles sorted by name, rules and bindings in the
// order the writer gave, two-space indent. Comments and key order of a
// hand-written file are not kept.
func CanonicalYAML(doc *Document) ([]byte, error) {
	c, err := clone(doc)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(c); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func mapValue(n *yaml.Node, key string) *yaml.Node {
	n = resolveAlias(n)
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return resolveAlias(n.Content[i+1])
		}
	}
	return nil
}

func maxLine(n *yaml.Node) int {
	m := n.Line
	for _, c := range n.Content {
		if l := maxLine(c); l > m {
			m = l
		}
	}
	return m
}

func collectLines(n *yaml.Node, into map[int]bool) {
	if n == nil {
		return
	}
	into[n.Line] = true
	for _, c := range n.Content {
		collectLines(c, into)
	}
}

// RuleLines returns the 1-based line range [start, end] of the rule with id
// in profile within a YAML document (FR-021a). The range starts at the rule's
// list item and ends before the next node of the document, without trailing
// blank lines.
func RuleLines(src []byte, profileName, id string) (start, end int, ok bool) {
	var root yaml.Node
	if err := yaml.Unmarshal(src, &root); err != nil || len(root.Content) != 1 {
		return 0, 0, false
	}
	rules := mapValue(mapValue(mapValue(root.Content[0], "profiles"), profileName), "rules")
	if rules == nil || rules.Kind != yaml.SequenceNode {
		return 0, 0, false
	}
	var item *yaml.Node
	for _, it := range rules.Content {
		if v := mapValue(it, "id"); v != nil && v.Value == id {
			item = resolveAlias(it)
			break
		}
	}
	if item == nil {
		return 0, 0, false
	}
	start = item.Line
	last := maxLine(item)
	lines := map[int]bool{}
	collectLines(root.Content[0], lines)
	next := 0
	for l := range lines {
		if l > last && (next == 0 || l < next) {
			next = l
		}
	}
	text := strings.Split(string(src), "\n")
	end = len(text)
	if next > 0 {
		end = next - 1
	}
	for end > last && strings.TrimSpace(text[end-1]) == "" {
		end--
	}
	if end < start {
		return 0, 0, false
	}
	return start, end, true
}

// String implements fmt.Stringer for log lines.
func (i Issue) String() string {
	if i.Path == "" {
		return fmt.Sprintf("%s: %s", i.Code, i.Message)
	}
	return fmt.Sprintf("%s: %s: %s", i.Path, i.Code, i.Message)
}
