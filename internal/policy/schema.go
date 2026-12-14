package policy

import _ "embed" // the JSON Schema is embedded

//go:generate cp policy-v1.schema.json ../../docs/schemas/policy-v1.schema.json

//go:embed policy-v1.schema.json
var schemaJSON []byte

// SchemaID is the $id of the policy document JSON Schema.
const SchemaID = "https://docs.mcpproxy.app/schemas/policy-v1.schema.json"

// Schema returns the JSON Schema of the policy document (FR-005). It checks
// structure only; Validate is the full validator. The same file is published
// as docs/schemas/policy-v1.schema.json (kept identical by go generate and
// schema_test.go).
func Schema() []byte {
	out := make([]byte, len(schemaJSON))
	copy(out, schemaJSON)
	return out
}
