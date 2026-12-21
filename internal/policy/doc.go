// Package policy holds the mcpproxy policy document (Spec 149,
// `mcpproxy.policy/v1`): its types, strict parsing, the one validator,
// the JSON Schema, the canonical form and content hash, the converter to and
// from the Spec 108 profile configuration, the structural diff and the
// compiled form.
//
// The package is a leaf for the rest of the core: it imports
// internal/config, internal/profile and internal/auth, and never
// internal/server, internal/runtime or internal/httpapi (imports_test.go
// fails when one is added, directly or through another package), so the
// document logic is testable alone and usable by the CLI without a running
// core.
//
// Slice 1 of Spec 149: nothing reads the document at run time yet.
package policy
