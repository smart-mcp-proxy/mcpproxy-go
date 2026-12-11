package contracts

import (
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Issue #2231: the MCP schema (2025-06-18, 2025-11-25) says destructiveHint is
// "meaningful only when readOnlyHint == false" and defaults it to true, so an
// explicit readOnlyHint=true is a read tool whatever destructiveHint says.
// Every row below goes through the three classifiers that read the hints:
// call_with routing, the capability tier, and strict intent validation.
func TestReadOnlyHintPrecedence_Issue2231(t *testing.T) {
	tr, fa := true, false
	cases := []struct {
		name        string
		ann         *config.ToolAnnotations
		wantVariant string
		wantTier    Tier
	}{
		{"readOnly=true destructive=true", &config.ToolAnnotations{ReadOnlyHint: &tr, DestructiveHint: &tr}, ToolVariantRead, TierRead},
		{"readOnly=true destructive=false", &config.ToolAnnotations{ReadOnlyHint: &tr, DestructiveHint: &fa}, ToolVariantRead, TierRead},
		{"readOnly=true destructive=unset", &config.ToolAnnotations{ReadOnlyHint: &tr}, ToolVariantRead, TierRead},
		{"readOnly=false destructive=true", &config.ToolAnnotations{ReadOnlyHint: &fa, DestructiveHint: &tr}, ToolVariantDestructive, TierDestructive},
		{"readOnly=false destructive=false", &config.ToolAnnotations{ReadOnlyHint: &fa, DestructiveHint: &fa}, ToolVariantWrite, TierWrite},
		// Unchanged by #2231: no explicit readOnlyHint.
		{"readOnly=unset destructive=true", &config.ToolAnnotations{DestructiveHint: &tr}, ToolVariantDestructive, TierDestructive},
		{"readOnly=unset destructive=false", &config.ToolAnnotations{DestructiveHint: &fa}, ToolVariantRead, TierUnannotated},
		{"readOnly=unset destructive=unset (non-nil)", &config.ToolAnnotations{IdempotentHint: &tr}, ToolVariantRead, TierUnannotated},
		{"readOnly=false destructive=unset", &config.ToolAnnotations{ReadOnlyHint: &fa}, ToolVariantWrite, TierWrite},
		{"nil annotations", nil, ToolVariantRead, TierUnannotated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DeriveCallWith(tc.ann); got != tc.wantVariant {
				t.Errorf("DeriveCallWith = %q, want %q", got, tc.wantVariant)
			}
			if got := AnnotationTier(tc.ann); got != tc.wantTier {
				t.Errorf("AnnotationTier = %q, want %q", got, tc.wantTier)
			}
			// Strict validation must admit exactly the variants at or above
			// the derived one: read < write < destructive.
			rank := map[string]int{ToolVariantRead: 0, ToolVariantWrite: 1, ToolVariantDestructive: 2}
			for _, variant := range []string{ToolVariantRead, ToolVariantWrite, ToolVariantDestructive} {
				intent := IntentDeclaration{}
				err := intent.ValidateAgainstServerAnnotations(variant, "s:t", tc.ann, true)
				// Today strict validation only refuses read/write on a
				// destructive tool; a write tool called through read is
				// informational. Keep that shape: refuse below destructive only.
				wantErr := tc.wantVariant == ToolVariantDestructive && rank[variant] < rank[ToolVariantDestructive]
				if (err != nil) != wantErr {
					t.Errorf("strict ValidateAgainstServerAnnotations(%s) err=%v, wantErr=%v", variant, err, wantErr)
				}
			}
		})
	}
}
