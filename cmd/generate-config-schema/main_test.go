//go:build !server

// The schema describes the personal edition, where the server-edition and
// auth-broker blocks are opaque; the server build types them in full.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// TestSchemaInSync fails when schema/mcp_config.schema.json no longer matches
// the config types. Fix: `go run ./cmd/generate-config-schema` from the
// module root.
func TestSchemaInSync(t *testing.T) {
	root := filepath.Join("..", "..")
	want, err := generate(root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(outputPath)))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("%s is out of date: run `go run ./cmd/generate-config-schema` from the module root", outputPath)
	}
}

// TestSchemaAcceptsExamples checks the schema compiles and accepts the
// example configs shipped in the repository.
func TestSchemaAcceptsExamples(t *testing.T) {
	root := filepath.Join("..", "..")
	c := jsonschema.NewCompiler()
	sch, err := c.Compile(filepath.Join(root, filepath.FromSlash(outputPath)))
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range []string{
		`{"$schema": "x", "listen": "127.0.0.1:8080", "call_tool_timeout": "2m", "mcpServers": [{"name": "gh", "url": "https://example.com/mcp", "protocol": "http", "enabled": true}]}`,
		`{}`,
	} {
		inst, err := jsonschema.UnmarshalJSON(strings.NewReader(doc))
		if err != nil {
			t.Fatal(err)
		}
		if err := sch.Validate(inst); err != nil {
			t.Errorf("schema rejects %s: %v", doc, err)
		}
	}
	// VS Code reads these from the root to allow JSONC, which the loader accepts.
	got, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(outputPath)))
	for _, kw := range []string{`"allowComments": true`, `"allowTrailingCommas": true`} {
		if !strings.Contains(string(got), kw) {
			t.Errorf("schema lacks %s", kw)
		}
	}
	bad, _ := jsonschema.UnmarshalJSON(strings.NewReader(`{"tools_limit": "fifteen"}`))
	if sch.Validate(bad) == nil {
		t.Error("schema accepts a string tools_limit")
	}
}
