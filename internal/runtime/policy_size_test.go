package runtime

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
)

// Round-1 review: a write may not commit a document the loader would refuse.
func TestCheckDocumentSize_RefusesADocumentOverTheLoaderLimit(t *testing.T) {
	rules := []policy.Rule{}
	doc := &policy.Document{Version: policy.Version, Profiles: map[string]policy.Profile{"p": {Servers: []string{"s"}, Rules: &rules}}}
	if err := checkDocumentSize(doc); err != nil {
		t.Fatalf("small document: %v", err)
	}
	long := strings.Repeat("x", 4000)
	for i := 0; i < 400; i++ {
		rules = append(rules, policy.Rule{ID: fmt.Sprintf("r%d", i), Effect: policy.EffectDeny, Tools: []string{"s:t"}, Description: long})
	}
	err := checkDocumentSize(doc)
	var inv *PolicyInvalidError
	if !errors.As(err, &inv) || inv.Errors[0].Code != policy.CodeTooLarge {
		t.Fatalf("want too_large, got %v", err)
	}
	// A scoped caller learns the size, not another profile's content.
	_, serr := scopeOutcome("other", nil, err)
	if !errors.As(serr, &inv) || inv.Errors[0].Code != policy.CodeTooLarge {
		t.Fatalf("scoped: %v", serr)
	}
}
