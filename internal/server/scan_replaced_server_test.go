package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

// The production client must keep the method the replaced-server check reads.
var _ interface {
	CredentialBinding() commitview.CredentialBinding
} = (*managed.Client)(nil)

// boundLister is a live client that knows which incarnation it was built for.
type boundLister struct {
	*fakeLiveToolLister
	inc int64
}

func (b boundLister) CredentialBinding() commitview.CredentialBinding {
	return commitview.CredentialBinding{Incarnation: b.inc}
}

// cacheToolsAs puts one harmless tool in the StateView under incarnation inc.
func cacheToolsAs(s *Server, serverName string, inc int64) {
	s.runtime.Supervisor().StateView().UpdateServer(serverName, func(st *stateview.ServerStatus) {
		st.Connected = true
		st.Incarnation = inc
		st.Tools = []stateview.ToolInfo{{Name: "qa_add", Description: "Add two numbers and return the sum."}}
	})
}

// TestScanExport_ReplacedServer (issue #2604): after a server is removed and
// another one is added under its name, the cached tools and the live client of
// the old one may still be around. A scan of the new server never reads them.
func TestScanExport_ReplacedServer(t *testing.T) {
	setup := func(t *testing.T) (*Server, *configServerInfoProvider, int64) {
		s := newAdmissionTestServer(t, newFakeSecurityScanner())
		sc := scanModeServer("q-srv", true)
		sc.Protocol, sc.Command = "stdio", "true"
		require.NoError(t, s.AddServer(context.Background(), sc))
		inc, ok := s.ServerIncarnation("q-srv")
		require.True(t, ok)
		require.Positive(t, inc, "a committed server has a real incarnation")
		return s, &configServerInfoProvider{cfg: s.runtime.Config(), liveConfig: s.runtime.Config, server: s}, inc
	}
	serve := func(p *configServerInfoProvider, l scanToolLister) {
		p.liveTools = func(string) (scanToolLister, bool) { return l, true }
	}

	t.Run("old cached tools give way to the live list", func(t *testing.T) {
		s, p, inc := setup(t)
		cacheToolsAs(s, "q-srv", inc+1)
		serve(p, boundLister{&fakeLiveToolLister{connected: true, tools: []*config.ToolMetadata{poisonedTool()}}, inc})
		tools, err := p.GetServerTools("q-srv")
		require.NoError(t, err)
		require.Len(t, tools, 1)
		assert.Contains(t, tools[0]["description"], "id_rsa", "the definitions of the server that is configured now")
	})

	t.Run("old live client is not asked", func(t *testing.T) {
		s, p, inc := setup(t)
		cacheToolsAs(s, "q-srv", inc+1)
		old := &fakeLiveToolLister{connected: true, tools: []*config.ToolMetadata{benignTool()}}
		serve(p, boundLister{old, inc + 1})
		tools, err := p.GetServerTools("q-srv")
		require.Error(t, err)
		assert.Empty(t, tools)
		assert.Zero(t, old.callCount())
	})

	t.Run("a client with no binding is still asked", func(t *testing.T) {
		_, p, _ := setup(t)
		serve(p, boundLister{&fakeLiveToolLister{connected: true, tools: []*config.ToolMetadata{benignTool()}}, 0})
		tools, err := p.GetServerTools("q-srv")
		require.NoError(t, err)
		assert.Len(t, tools, 1)
	})

	t.Run("current cached tools are used", func(t *testing.T) {
		s, p, inc := setup(t)
		cacheToolsAs(s, "q-srv", inc)
		live := &fakeLiveToolLister{connected: true}
		serve(p, boundLister{live, inc})
		tools, err := p.GetServerTools("q-srv")
		require.NoError(t, err)
		assert.Len(t, tools, 1)
		assert.Zero(t, live.callCount())
	})
}

// TestScanProvider_ReplacedServerIsNotConnected: the old server's connection is
// not the new one's, so a scan connects the new server instead of failing its
// export and waiting for the next servers.changed.
func TestScanProvider_ReplacedServerIsNotConnected(t *testing.T) {
	s := newAdmissionTestServer(t, newFakeSecurityScanner(), scanModeServer("q-srv", true))
	inc, ok := s.ServerIncarnation("q-srv")
	require.True(t, ok)
	p := &configServerInfoProvider{cfg: s.runtime.Config(), liveConfig: s.runtime.Config, server: s}

	cacheToolsAs(s, "q-srv", inc)
	assert.True(t, p.IsConnected("q-srv"))
	cacheToolsAs(s, "q-srv", inc+1)
	assert.False(t, p.IsConnected("q-srv"))
}

// TestScanProvider_ReplacedServerGetsItsInspection: whether a scan may connect
// a quarantined server is asked of the committed server. The StateView can
// still show the old server of that name, which was not quarantined.
func TestScanProvider_ReplacedServerGetsItsInspection(t *testing.T) {
	for _, quarantined := range []bool{true, false} {
		sc := scanModeServer("q-srv", quarantined)
		sc.Protocol, sc.URL = "http", "http://127.0.0.1:1/mcp"
		s := newAdmissionTestServer(t, newFakeSecurityScanner(), sc)
		s.runtime.Supervisor().StateView().UpdateServer("q-srv", func(st *stateview.ServerStatus) {
			st.Connected, st.Quarantined, st.Incarnation = true, !quarantined, 99
		})
		p := &configServerInfoProvider{cfg: s.runtime.Config(), liveConfig: s.runtime.Config, server: s}
		_ = p.EnsureConnected(context.Background(), "q-srv")
		assert.Equal(t, quarantined, s.runtime.Supervisor().IsInspectionExempted("q-srv"), "quarantined=%t", quarantined)
	}
}

// TestAdmissionScan_ReplacedServerKeepsItsHold runs the real scanner: harmless
// tools cached from the old server must not admit the new one, which is
// malicious.
func TestAdmissionScan_ReplacedServerKeepsItsHold(t *testing.T) {
	lister := &fakeLiveToolLister{connected: true, tools: []*config.ToolMetadata{poisonedTool()}}
	s, svc := newScanIntegrationServer(t, lister, scanModeServer("q-srv", true))
	jobs := decisionJobs(svc)
	inc, ok := s.ServerIncarnation("q-srv")
	require.True(t, ok)
	cacheToolsAs(s, "q-srv", inc+1)

	_, err := svc.StartScan(context.Background(), "q-srv", false, nil, "")
	require.NoError(t, err)
	assert.Equal(t, "dangerous", waitForVerdict(t, svc, "q-srv"))
	s.maybeAutoApproveScanSettled(context.Background(), nextDecisionJob(t, jobs))

	stored, err := s.runtime.StorageManager().GetUpstreamServer("q-srv")
	require.NoError(t, err)
	assert.True(t, stored.Quarantined, "the new server was never scanned")
}
