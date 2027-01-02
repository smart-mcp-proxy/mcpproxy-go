package diagnostics

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// Spec 135 FR-009: the changed-server code has a catalog entry, a page on disk
// and its place in the index and the sidebar.
func TestOAuthIssuerChanged_CatalogAndDocs(t *testing.T) {
	const code = "MCPX_OAUTH_ISSUER_CHANGED"
	if _, ok := Get(Code(code)); !ok {
		t.Fatalf("%s has no catalog entry", code)
	}
	if IsPermanent(Code(code)) {
		t.Errorf("the upstream can go back to the server the sign-in belongs to")
	}
	for _, f := range []struct{ path, want string }{
		{"../../docs/errors/" + code + ".md", "id: " + code},
		{"../../docs/errors/README.md", code + ".md"},
		{"../../website/sidebars.js", "'errors/" + code + "'"},
	} {
		raw, err := os.ReadFile(f.path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), f.want) {
			t.Errorf("%s lacks %q", f.path, f.want)
		}
	}
	msg := "OAuth authentication required for gh: " + code + ": this server now uses a different authorization server (https://a → https://b). Sign in again to use it. login available via Web UI"
	if got := Classify(errors.New(msg), ClassifierHints{}); got != Code(code) {
		t.Errorf("Classify = %q", got)
	}
	if got := Classify(errors.New("provider error (reference "+code+")"), ClassifierHints{}); got == Code(code) {
		t.Errorf("a bare mention of the code classified as the change")
	}
}
