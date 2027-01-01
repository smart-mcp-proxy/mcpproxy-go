package hash

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSafetyHintsEffectiveValues(t *testing.T) {
	require.Empty(t, SafetyHints(nil, nil, nil, nil))
	for mask := 0; mask < 16; mask++ {
		ro, de, id, ow := mask&1 != 0, mask&2 != 0, mask&4 != 0, mask&8 != 0
		want := fmt.Sprintf("readOnly=%t,destructive=%t,idempotent=%t,openWorld=%t", ro, de, id, ow)
		if mask == 10 {
			want = ""
		}
		require.Equal(t, want, SafetyHints(&ro, &de, &id, &ow))
	}
}

func TestToolAdmissionDigestContracts(t *testing.T) {
	base := ToolAdmissionDigest("a", "", "", "")
	for _, input := range []string{"null", `{"type":"object", "properties":{}}`} {
		require.Equal(t, base, ToolAdmissionDigest("a", input, "null", ""))
	}
	for _, different := range []string{
		ToolAdmissionDigest("A", "", "", ""),
		ToolAdmissionDigest("a", "{}", "", ""),
		ToolAdmissionDigest("a", "", "{}", ""),
		ToolAdmissionDigest("a", "", "", "changed"),
		ToolAdmissionDigest("a", "null false", "", ""),
	} {
		require.NotEqual(t, base, different)
	}
	first := `{"const":9007199254740992}`
	second := `{"const":9007199254740993}`
	require.NotEqual(t, ToolAdmissionDigest("", first, "", ""), ToolAdmissionDigest("", second, "", ""))
	require.NotEqual(t, ToolAdmissionDigest("", "", first, ""), ToolAdmissionDigest("", "", second, ""))
}
