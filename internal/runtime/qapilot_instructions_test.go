package runtime

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/qapilot"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 146: the qapilot instructions inventory on the real runtime. Status
// and served text are compared with the model after every step.
func TestQAPilot_InstructionsScenarios(t *testing.T) {
	for _, sc := range qapilot.InstructionsScenarios {
		t.Run(sc.ID, func(t *testing.T) {
			qapilot.Track(t, sc.ID, sc.Requirements...)
			g := newInstrRig(t, func(c *config.ServerConfig) {
				c.TrustMode = string(sc.Trust)
				c.Quarantined = sc.Quarantined
			}, nil)
			g.setDirty(qapilot.InstrHostile.Text)
			m := qapilot.NewInstrModel(sc.Trust, sc.Quarantined)
			for i, a := range sc.Steps {
				label := fmt.Sprintf("%s step %d (%s)", sc.ID, i+1, a.Kind)
				switch a.Kind {
				case qapilot.InstrCapture:
					g.capture(a.Text.Text)
				case qapilot.InstrApprove:
					_, err := g.rt.ApproveInstructionsReviewedAt(adminCtx(), instrSrv, storage.InstructionsHash(m.Current.Text), "op", 0)
					require.NoError(t, err, label)
				case qapilot.InstrBlock, qapilot.InstrUnblock:
					_, err := g.rt.SetInstructionsBlockedAt(adminCtx(), instrSrv, a.Kind == qapilot.InstrBlock, "op", 0)
					require.NoError(t, err, label)
				}
				m.Apply(a)
				rec := g.rec(t)
				status := "none"
				if rec != nil {
					status = rec.Status
				}
				require.Equal(t, m.Status, status, "%s: status", label)
				served, _ := g.served()
				require.Equal(t, m.Served(), served, "%s: served text", label)
			}
		})
	}
}
