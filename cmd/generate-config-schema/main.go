// Command generate-config-schema writes schema/mcp_config.schema.json, the
// JSON Schema of mcp_config.json, from the config.Config type: property types
// come from the Go types, descriptions from their doc comments and defaults
// from config.DefaultConfig(). Nothing in the schema is written by hand.
//
// Run it from the module root after changing the config types:
//
//	go run ./cmd/generate-config-schema
//
// TestSchemaInSync fails while the committed file is out of date.
package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

const (
	modulePath = "github.com/smart-mcp-proxy/mcpproxy-go"
	outputPath = "schema/mcp_config.schema.json"
)

func main() {
	out, err := generate(".")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.WriteFile(outputPath, out, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// generate builds the schema; root is the module root, where the config
// types' source is read for their doc comments.
func generate(root string) ([]byte, error) {
	cfgType := reflect.TypeFor[config.Config]()
	s, err := jsonschema.ForType(cfgType, &jsonschema.ForOptions{
		TypeSchemas: map[reflect.Type]*jsonschema.Schema{
			reflect.TypeFor[config.Duration](): {
				Type:        "string",
				Description: `A duration such as "30s", "5m" or "1h30m".`,
			},
			// A Duration that also accepts a bare numeric 0; the schema keeps
			// the documented "30s"/"15m" string spelling.
			reflect.TypeFor[config.IdleSleepDuration](): {
				Type:        "string",
				Description: `A duration such as "30s", "5m" or "1h30m".`,
			},
			// Opaque in the personal edition: the block is kept as written.
			reflect.TypeFor[config.AuthBrokerConfig]():    {Type: "object"},
			reflect.TypeFor[config.ServerEditionConfig](): {Type: "object"},
		},
	})
	if err != nil {
		return nil, err
	}

	docs, err := fieldDocs(root, cfgType)
	if err != nil {
		return nil, err
	}
	describe(s, cfgType, docs, map[reflect.Type]bool{})

	defaults, err := json.Marshal(config.DefaultConfig())
	if err != nil {
		return nil, err
	}
	var defaultDoc map[string]any
	if err := json.Unmarshal(defaults, &defaultDoc); err != nil {
		return nil, err
	}
	addDefaults(s, defaultDoc)

	s.Schema = "https://json-schema.org/draft/2020-12/schema"
	s.ID = config.ConfigSchemaURL
	s.Title = "MCPProxy configuration"
	s.Description = "mcp_config.json. Settings left out take their default value, so the file only needs the ones you change. Comments and trailing commas are allowed."
	relax(s)
	// VS Code keywords: without them it marks comments and trailing commas,
	// which the loader accepts, as errors.
	s.Extra = map[string]any{"allowComments": true, "allowTrailingCommas": true}
	s.Properties["$schema"] = &jsonschema.Schema{Type: "string", Description: "The JSON Schema this file follows, for editor completion and validation."}

	out, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// relax drops "required" (every setting has a default, so a file may leave
// any of them out) and "additionalProperties": false (the loader ignores keys
// it does not know, and still reads legacy ones such as "teams").
func relax(s *jsonschema.Schema) {
	if s == nil {
		return
	}
	s.Required = nil
	if b, _ := json.Marshal(s.AdditionalProperties); string(b) == "false" {
		s.AdditionalProperties = nil
	}
	for _, p := range s.Properties {
		relax(p)
	}
	relax(s.Items)
	relax(s.AdditionalProperties)
}

// describe copies each struct field's doc comment onto its property schema,
// walking into nested structs, slices, maps and pointers.
func describe(s *jsonschema.Schema, t reflect.Type, docs map[string]string, seen map[reflect.Type]bool) {
	if s == nil {
		return
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		describe(s.Items, t.Elem(), docs, seen)
	case reflect.Map:
		describe(s.AdditionalProperties, t.Elem(), docs, seen)
	case reflect.Struct:
		if seen[t] {
			return
		}
		seen[t] = true
		defer delete(seen, t)
		for i := range t.NumField() {
			f := t.Field(i)
			if f.Anonymous {
				describe(s, f.Type, docs, seen)
				continue
			}
			name, ok := jsonName(f)
			if !ok {
				continue
			}
			prop := s.Properties[name]
			if prop == nil {
				continue
			}
			if d := docs[t.PkgPath()+"."+t.Name()+"."+f.Name]; d != "" {
				if !strings.HasSuffix(d, ".") {
					d += "."
				}
				prop.Description = strings.TrimSpace(d + " " + prop.Description)
			}
			describe(prop, f.Type, docs, seen)
		}
	}
}

// addDefaults records the default of every scalar setting. Lists and objects
// are left out: several of them depend on the platform.
func addDefaults(s *jsonschema.Schema, defaults map[string]any) {
	for name, v := range defaults {
		prop := s.Properties[name]
		if prop == nil {
			continue
		}
		switch v := v.(type) {
		case map[string]any:
			addDefaults(prop, v)
		case string, float64, bool:
			b, _ := json.Marshal(v)
			prop.Default = b
		}
	}
}

func jsonName(f reflect.StructField) (string, bool) {
	if !f.IsExported() {
		return "", false
	}
	tag := f.Tag.Get("json")
	if tag == "-" {
		return "", false
	}
	name, _, _ := strings.Cut(tag, ",")
	if name == "" {
		name = f.Name
	}
	return name, true
}

// fieldDocs reads the doc comment (its first paragraph) of every struct field
// in the module packages the config type reaches, keyed by
// "<pkg path>.<type>.<field>".
func fieldDocs(root string, t reflect.Type) (map[string]string, error) {
	pkgs := map[string]bool{}
	collectPackages(t, pkgs, map[reflect.Type]bool{})
	docs := map[string]string{}
	fset := token.NewFileSet()
	for pkg := range pkgs {
		dir := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(pkg, modulePath+"/")))
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, file, nil, parser.ParseComments)
			if err != nil {
				return nil, err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				ts, ok := n.(*ast.TypeSpec)
				if !ok {
					return true
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					return true
				}
				for _, field := range st.Fields.List {
					// A trailing comment is always about its field; a comment
					// above a field that has one heads a group of fields.
					doc := field.Comment
					if doc == nil {
						doc = field.Doc
					}
					text := firstParagraph(doc.Text())
					for _, name := range field.Names {
						key := pkg + "." + ts.Name.Name + "." + name.Name
						if _, dup := docs[key]; !dup && text != "" {
							docs[key] = text
						}
					}
				}
				return true
			})
		}
	}
	return docs, nil
}

func collectPackages(t reflect.Type, pkgs map[string]bool, seen map[reflect.Type]bool) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || seen[t] {
		return
	}
	seen[t] = true
	if strings.HasPrefix(t.PkgPath(), modulePath+"/") {
		pkgs[t.PkgPath()] = true
	}
	for i := range t.NumField() {
		collectPackages(t.Field(i).Type, pkgs, seen)
	}
}

// firstParagraph joins the first paragraph of a doc comment into one line.
func firstParagraph(text string) string {
	para, _, _ := strings.Cut(strings.TrimSpace(text), "\n\n")
	return strings.Join(strings.Fields(para), " ")
}
