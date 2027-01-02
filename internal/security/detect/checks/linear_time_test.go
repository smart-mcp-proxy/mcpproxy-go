package checks

import (
	"testing"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/detect"
)

// requireLinearInspect fails when Inspect costs clearly more than linear time
// in n. It compares n with 8n on the same machine (linear is about 8x,
// quadratic about 64x), so a slow CI runner cannot fail it the way a fixed
// limit does. A pause during one run is not a cost: one good round of three
// is enough.
func requireLinearInspect(t *testing.T, name string, n int, text func(n int) string) {
	t.Helper()
	c := &PhraseInjection{}
	run := func(n int) time.Duration {
		tv := phraseView(text(n), "")
		start := time.Now()
		c.Inspect(tv, detect.RegistryView{})
		return time.Since(start)
	}
	run(n / 10) // warm up
	var small, large time.Duration
	for range 3 {
		small, large = min(run(n), run(n)), run(8*n)
		t.Logf("%s: n=%d %v, n=%d %v", name, n, small, 8*n, large)
		if large <= 25*small+100*time.Millisecond {
			return
		}
	}
	t.Errorf("%s: Inspect is super-linear: n=%d %v, n=%d %v", name, n, small, 8*n, large)
}
