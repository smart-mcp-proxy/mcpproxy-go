package policy

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"
)

func compiledSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(Schema()))
	if err != nil {
		t.Fatalf("schema is not JSON: %v", err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(SchemaID, doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile(SchemaID)
	if err != nil {
		t.Fatalf("schema does not compile: %v", err)
	}
	return s
}

// yamlToJSONValue converts a YAML (or JSON) document into the value form the
// schema validator takes.
func yamlToJSONValue(t *testing.T, src []byte) any {
	t.Helper()
	var v any
	if err := yaml.Unmarshal(src, &v); err != nil {
		t.Fatalf("yaml: %v", err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json: %v", err)
	}
	out, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSchema_AcceptsValidDocuments(t *testing.T) {
	s := compiledSchema(t)
	valid := []string{sampleYAML, sampleJSON, canonicalBase, "version: mcpproxy.policy/v1\nprofiles: {}\n"}
	for _, fx := range loadEquivalenceFixtures(t) {
		doc, _ := fixtureDocument(t, fx)
		b, err := CanonicalJSON(doc)
		if err != nil {
			t.Fatal(err)
		}
		valid = append(valid, string(b))
		y, err := CanonicalYAML(doc)
		if err != nil {
			t.Fatal(err)
		}
		valid = append(valid, string(y))
	}
	for i, src := range valid {
		if err := s.Validate(yamlToJSONValue(t, []byte(src))); err != nil {
			t.Errorf("valid document %d rejected: %v\n%s", i, err, src)
		}
	}
}

func TestSchema_RejectsStructuralErrors(t *testing.T) {
	s := compiledSchema(t)
	n := 0
	for _, tc := range validateCases {
		if !tc.structural {
			continue
		}
		n++
		if err := s.Validate(yamlToJSONValue(t, []byte(tc.doc))); err == nil {
			t.Errorf("%s: the schema accepted a structurally invalid document", tc.name)
		}
	}
	if n < 30 {
		t.Fatalf("only %d structural cases", n)
	}
}

// schemaDefs maps each document type to its $defs entry.
var schemaDefs = map[reflect.Type]string{
	reflect.TypeOf(Document{}):     "",
	reflect.TypeOf(Profile{}):      "profile",
	reflect.TypeOf(Capabilities{}): "capabilities",
	reflect.TypeOf(Rule{}):         "rule",
	reflect.TypeOf(Match{}):        "match",
	reflect.TypeOf(Limit{}):        "limit",
	reflect.TypeOf(Matcher{}):      "matcher",
	reflect.TypeOf(Binding{}):      "binding",
	reflect.TypeOf(Subject{}):      "subject",
}

// TestSchema_CoversEveryStructField fails when a struct field has no schema
// property, when a schema property has no field, and when a field's json and
// yaml tags differ.
func TestSchema_CoversEveryStructField(t *testing.T) {
	var raw map[string]any
	if err := json.Unmarshal(Schema(), &raw); err != nil {
		t.Fatal(err)
	}
	defs, _ := raw["$defs"].(map[string]any)
	propsOf := func(def string) map[string]any {
		node := raw
		if def != "" {
			node, _ = defs[def].(map[string]any)
		}
		if node == nil {
			t.Fatalf("schema has no $defs/%s", def)
		}
		props, _ := node["properties"].(map[string]any)
		if node["additionalProperties"] != false {
			t.Errorf("$defs/%s must set additionalProperties: false", def)
		}
		return props
	}
	for rt, def := range schemaDefs {
		props := propsOf(def)
		fields := map[string]bool{}
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			if !f.IsExported() {
				continue
			}
			jt := strings.Split(f.Tag.Get("json"), ",")[0]
			yt := strings.Split(f.Tag.Get("yaml"), ",")[0]
			if jt == "" || yt == "" {
				t.Errorf("%s.%s: missing json or yaml tag", rt.Name(), f.Name)
				continue
			}
			if jt != yt {
				t.Errorf("%s.%s: json tag %q differs from yaml tag %q", rt.Name(), f.Name, jt, yt)
			}
			fields[jt] = true
			if _, ok := props[jt]; !ok {
				t.Errorf("%s.%s: no schema property %q in $defs/%s", rt.Name(), f.Name, jt, def)
			}
		}
		for p := range props {
			if !fields[p] {
				t.Errorf("$defs/%s property %q has no struct field in %s", def, p, rt.Name())
			}
		}
	}
	// Issue is part of the API answer, not the document; its tags must agree too.
	rt := reflect.TypeOf(Issue{})
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if f.Tag.Get("json") != f.Tag.Get("yaml") {
			t.Errorf("Issue.%s: json and yaml tags differ", f.Name)
		}
	}
}

// TestSchema_DocsCopyIsIdentical pins the go:generate copy published with the
// docs (FR-005).
func TestSchema_DocsCopyIsIdentical(t *testing.T) {
	docs, err := os.ReadFile(filepath.Join("..", "..", "docs", "schemas", "policy-v1.schema.json"))
	if err != nil {
		t.Fatalf("docs copy missing (run go generate ./internal/policy): %v", err)
	}
	if !bytes.Equal(docs, Schema()) {
		t.Fatal("docs/schemas/policy-v1.schema.json differs from internal/policy/policy-v1.schema.json: run go generate ./internal/policy")
	}
}
