package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Matcher checks one argument path (spec "Argument matchers"). It holds
// Optional and exactly one kind; Validate enforces "exactly one". Every kind
// field is a pointer or a slice so a present kind is told apart from an
// absent one, including `equals: null` (a present null operand).
//
// Matcher decodes itself (UnmarshalYAML / UnmarshalJSON) because a null
// operand must stay present and an unknown kind must be an error; it encodes
// itself so only the kinds that are present are written.
type Matcher struct {
	Optional bool `json:"optional,omitempty" yaml:"optional,omitempty"`

	Equals     *Scalar  `json:"equals,omitempty" yaml:"equals,omitempty"`
	NotEquals  *Scalar  `json:"not_equals,omitempty" yaml:"not_equals,omitempty"`
	OneOf      []Scalar `json:"one_of,omitempty" yaml:"one_of,omitempty"`
	NotOneOf   []Scalar `json:"not_one_of,omitempty" yaml:"not_one_of,omitempty"`
	SubsetOf   []Scalar `json:"subset_of,omitempty" yaml:"subset_of,omitempty"`
	Prefix     *string  `json:"prefix,omitempty" yaml:"prefix,omitempty"`
	Suffix     *string  `json:"suffix,omitempty" yaml:"suffix,omitempty"`
	Glob       *string  `json:"glob,omitempty" yaml:"glob,omitempty"`
	Matches    *string  `json:"matches,omitempty" yaml:"matches,omitempty"`
	NotMatches *string  `json:"not_matches,omitempty" yaml:"not_matches,omitempty"`
	PathPrefix []string `json:"path_prefix,omitempty" yaml:"path_prefix,omitempty"`
	Min        *float64 `json:"min,omitempty" yaml:"min,omitempty"`
	Max        *float64 `json:"max,omitempty" yaml:"max,omitempty"`
	MaxLength  *int     `json:"max_length,omitempty" yaml:"max_length,omitempty"`
	MinLength  *int     `json:"min_length,omitempty" yaml:"min_length,omitempty"`
	Present    *bool    `json:"present,omitempty" yaml:"present,omitempty"`
	Forbid     *bool    `json:"forbid,omitempty" yaml:"forbid,omitempty"`
}

// Scalar is a matcher operand: a string, a number (float64), a boolean or
// null (Value == nil).
type Scalar struct {
	Value any
}

// MarshalJSON encodes the operand itself.
func (s Scalar) MarshalJSON() ([]byte, error) { return json.Marshal(s.Value) }

// MarshalYAML encodes the operand itself.
func (s Scalar) MarshalYAML() (any, error) { return scalarNode(s.Value), nil }

const optionalKey = "optional"

// matcherField maps a key to the Matcher field index, built from the yaml
// tags so the two cannot drift.
var matcherField = func() map[string]int {
	out := map[string]int{}
	rt := reflect.TypeOf(Matcher{})
	for i := 0; i < rt.NumField(); i++ {
		out[strings.Split(rt.Field(i).Tag.Get("yaml"), ",")[0]] = i
	}
	return out
}()

// MatcherKinds returns the matcher kind names in declaration order.
func MatcherKinds() []string {
	rt := reflect.TypeOf(Matcher{})
	out := make([]string, 0, rt.NumField()-1)
	for i := 0; i < rt.NumField(); i++ {
		if k := strings.Split(rt.Field(i).Tag.Get("yaml"), ",")[0]; k != optionalKey {
			out = append(out, k)
		}
	}
	return out
}

// Kinds returns the names of the kinds present in m.
func (m Matcher) Kinds() []string {
	rv := reflect.ValueOf(m)
	var out []string
	for _, k := range MatcherKinds() {
		if !rv.Field(matcherField[k]).IsNil() {
			out = append(out, k)
		}
	}
	return out
}

var (
	tScalarPtr  = reflect.TypeOf((*Scalar)(nil))
	tScalarList = reflect.TypeOf([]Scalar(nil))
	tStringPtr  = reflect.TypeOf((*string)(nil))
	tStringList = reflect.TypeOf([]string(nil))
	tFloatPtr   = reflect.TypeOf((*float64)(nil))
	tIntPtr     = reflect.TypeOf((*int)(nil))
	tBoolPtr    = reflect.TypeOf((*bool)(nil))
	tBool       = reflect.TypeOf(false)
)

func resolveAlias(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// scalarFromNode converts a YAML scalar node into an operand.
func scalarFromNode(n *yaml.Node) (any, error) {
	n = resolveAlias(n)
	if n == nil || n.Kind != yaml.ScalarNode {
		return nil, errors.New("must be a string, number, boolean or null")
	}
	switch n.ShortTag() {
	case "!!null":
		return nil, nil
	case "!!str", "!!timestamp":
		return n.Value, nil
	case "!!bool":
		var b bool
		if err := n.Decode(&b); err != nil {
			return nil, err
		}
		return b, nil
	case "!!int", "!!float":
		return numberFromNode(n)
	}
	return nil, fmt.Errorf("unsupported value type %s", n.ShortTag())
}

func numberFromNode(n *yaml.Node) (float64, error) {
	n = resolveAlias(n)
	if n == nil || n.Kind != yaml.ScalarNode || (n.ShortTag() != "!!int" && n.ShortTag() != "!!float") {
		return 0, errors.New("must be a number")
	}
	var v any
	if err := n.Decode(&v); err != nil {
		return 0, err
	}
	var f float64
	switch x := v.(type) {
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	case uint64:
		f = float64(x)
	case float64:
		f = x
	default:
		return 0, errors.New("must be a number")
	}
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, errors.New("must be a finite number")
	}
	return f, nil
}

func stringFromNode(n *yaml.Node) (string, error) {
	n = resolveAlias(n)
	if n == nil || n.Kind != yaml.ScalarNode || (n.ShortTag() != "!!str" && n.ShortTag() != "!!timestamp") {
		return "", errors.New("must be a string")
	}
	return n.Value, nil
}

// decodeMatcherValue decodes one matcher key's value node into field f.
func decodeMatcherValue(f reflect.Value, n *yaml.Node) error {
	n = resolveAlias(n)
	switch f.Type() {
	case tBool:
		if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!bool" {
			return errors.New("must be a boolean")
		}
		var b bool
		if err := n.Decode(&b); err != nil {
			return err
		}
		f.SetBool(b)
	case tBoolPtr:
		if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!bool" {
			return errors.New("must be a boolean")
		}
		var b bool
		if err := n.Decode(&b); err != nil {
			return err
		}
		f.Set(reflect.ValueOf(&b))
	case tScalarPtr:
		v, err := scalarFromNode(n)
		if err != nil {
			return err
		}
		f.Set(reflect.ValueOf(&Scalar{Value: v}))
	case tScalarList:
		if n.Kind != yaml.SequenceNode {
			return errors.New("must be a list of strings, numbers, booleans or nulls")
		}
		list := make([]Scalar, 0, len(n.Content))
		for _, item := range n.Content {
			v, err := scalarFromNode(item)
			if err != nil {
				return err
			}
			list = append(list, Scalar{Value: v})
		}
		f.Set(reflect.ValueOf(list))
	case tStringPtr:
		s, err := stringFromNode(n)
		if err != nil {
			return err
		}
		f.Set(reflect.ValueOf(&s))
	case tStringList:
		if n.Kind != yaml.SequenceNode {
			return errors.New("must be a list of strings")
		}
		list := make([]string, 0, len(n.Content))
		for _, item := range n.Content {
			s, err := stringFromNode(item)
			if err != nil {
				return err
			}
			list = append(list, s)
		}
		f.Set(reflect.ValueOf(list))
	case tFloatPtr:
		v, err := numberFromNode(n)
		if err != nil {
			return err
		}
		f.Set(reflect.ValueOf(&v))
	case tIntPtr:
		if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!int" {
			return errors.New("must be an integer")
		}
		var v int
		if err := n.Decode(&v); err != nil {
			return errors.New("must be an integer")
		}
		f.Set(reflect.ValueOf(&v))
	default:
		return fmt.Errorf("internal: unsupported matcher field type %s", f.Type())
	}
	return nil
}

// UnmarshalYAML decodes a matcher strictly: unknown kinds and operands of
// the wrong type are errors.
func (m *Matcher) UnmarshalYAML(n *yaml.Node) error {
	n = resolveAlias(n)
	if n == nil || n.Kind != yaml.MappingNode {
		return errors.New("a matcher must be a mapping")
	}
	*m = Matcher{}
	rv := reflect.ValueOf(m).Elem()
	seen := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i].Value
		idx, ok := matcherField[k]
		if !ok {
			return fmt.Errorf("unknown matcher kind %q", k)
		}
		if seen[k] {
			return fmt.Errorf("matcher key %q given twice", k)
		}
		seen[k] = true
		if err := decodeMatcherValue(rv.Field(idx), n.Content[i+1]); err != nil {
			return fmt.Errorf("matcher %s: %w", k, err)
		}
	}
	return nil
}

// UnmarshalJSON decodes a matcher with the same rules as UnmarshalYAML (JSON
// is read as YAML 1.2, of which it is a subset).
func (m *Matcher) UnmarshalJSON(data []byte) error {
	var n yaml.Node
	if err := yaml.Unmarshal(data, &n); err != nil {
		return err
	}
	if n.Kind == yaml.DocumentNode && len(n.Content) == 1 {
		return m.UnmarshalYAML(n.Content[0])
	}
	return errors.New("a matcher must be a JSON object")
}

// fields returns the present keys and their Go values in declaration order.
func (m Matcher) fields() ([]string, []any) {
	rv := reflect.ValueOf(m)
	rt := rv.Type()
	var keys []string
	var vals []any
	for i := 0; i < rt.NumField(); i++ {
		k := strings.Split(rt.Field(i).Tag.Get("yaml"), ",")[0]
		f := rv.Field(i)
		if k == optionalKey {
			continue
		}
		if f.IsNil() {
			continue
		}
		keys = append(keys, k)
		vals = append(vals, plainValue(f))
	}
	if m.Optional {
		keys = append(keys, optionalKey)
		vals = append(vals, true)
	}
	return keys, vals
}

// plainValue turns a present matcher field into plain Go data.
func plainValue(f reflect.Value) any {
	switch v := f.Interface().(type) {
	case *Scalar:
		return v.Value
	case []Scalar:
		out := make([]any, len(v))
		for i := range v {
			out[i] = v[i].Value
		}
		return out
	case *string:
		return *v
	case []string:
		return append([]string{}, v...)
	case *float64:
		return *v
	case *int:
		return *v
	case *bool:
		return *v
	}
	return nil
}

// MarshalJSON writes the present kinds (encoding/json sorts the keys).
func (m Matcher) MarshalJSON() ([]byte, error) {
	keys, vals := m.fields()
	obj := make(map[string]any, len(keys))
	for i, k := range keys {
		obj[k] = vals[i]
	}
	return json.Marshal(obj)
}

// MarshalYAML writes the present kinds in declaration order, `optional` last.
func (m Matcher) MarshalYAML() (any, error) {
	keys, vals := m.fields()
	node := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for i, k := range keys {
		node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k}, valueNode(vals[i]))
	}
	return node, nil
}

func valueNode(v any) *yaml.Node {
	switch x := v.(type) {
	case []any:
		n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Style: yaml.FlowStyle}
		for _, e := range x {
			n.Content = append(n.Content, scalarNode(e))
		}
		return n
	case []string:
		n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Style: yaml.FlowStyle}
		for _, e := range x {
			n.Content = append(n.Content, scalarNode(e))
		}
		return n
	}
	return scalarNode(v)
}

func scalarNode(v any) *yaml.Node {
	if v == nil {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
	}
	if t, ok := v.(time.Time); ok {
		v = t.Format(time.RFC3339Nano)
	}
	var n yaml.Node
	if err := n.Encode(v); err != nil {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: fmt.Sprint(v)}
	}
	return &n
}
