package managed

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/skills"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/skills/skillstest"
)

func TestManagedListSkillsCaptured(t *testing.T) {
	fx := skillstest.New(t)
	fx.AddSkill(skillstest.Skill{Path: "pdf", Files: map[string][]byte{"a.md": []byte("A")}})
	mc := connectedManagedTestClient(t, fx.URL())
	require.True(t, mc.SupportsSkills())

	before := captureSeq.Load()
	entries, errs, capture, err := mc.ListSkillsCaptured(context.Background())
	require.NoError(t, err)
	assert.Empty(t, errs)
	require.Len(t, entries, 1)
	assert.Greater(t, capture.Seq, before, "the capture is a fresh sequence")
	assert.Same(t, mc, capture.Client)
	assert.True(t, mc.CaptureIsCurrent(capture))

	_, _, capture2, err := mc.ListSkillsCaptured(context.Background())
	require.NoError(t, err)
	assert.Greater(t, capture2.Seq, capture.Seq)

	content, isText, _, err := mc.ReadSkillFile(context.Background(), entries[0].Files[0])
	require.NoError(t, err)
	assert.True(t, isText)
	assert.NotEmpty(t, content)
}

func TestManagedListSkillsCapturedStampedBeforeRequest(t *testing.T) {
	fx := skillstest.New(t)
	fx.AddSkill(skillstest.Skill{Path: "pdf"})
	mc := connectedManagedTestClient(t, fx.URL())

	// A reconnect while the request is in flight must make the capture stale:
	// the epoch is read before the request goes out.
	fx.SetDelay(50_000_000)
	done := make(chan InventoryCapture, 1)
	go func() {
		_, _, c, _ := mc.ListSkillsCaptured(context.Background())
		done <- c
	}()
	for fx.Count("skills/list") == 0 {
		time.Sleep(time.Millisecond)
	}
	mc.connectionEpoch.Add(1)
	c := <-done
	assert.False(t, mc.CaptureIsCurrent(c), "capture taken before the epoch moved is not current")
}

func TestManagedListSkillsTruncatedPassesThroughWithPartial(t *testing.T) {
	fx := skillstest.New(t, skillstest.WithPageSize(1))
	for i := 0; i < skills.MaxListPages+5; i++ {
		fx.AddSkill(skillstest.Skill{Path: fmt.Sprintf("s%03d", i)})
	}
	mc := connectedManagedTestClient(t, fx.URL())

	entries, _, capture, err := mc.ListSkillsCaptured(context.Background())
	var tr *skills.TruncatedError
	require.ErrorAs(t, err, &tr)
	assert.Len(t, entries, skills.MaxListPages)
	assert.NotZero(t, capture.Seq)
}

func TestManagedSkillsNotConnected(t *testing.T) {
	mc := newTestDisconnectedClient(t)
	assert.False(t, mc.SupportsSkills())
	_, _, _, err := mc.ListSkillsCaptured(context.Background())
	require.Error(t, err)
	_, _, _, err = mc.ReadSkillFile(context.Background(), skills.FileRef{})
	require.Error(t, err)
}

func TestManagedListSkillsNoRequestWithoutSupport(t *testing.T) {
	fx := skillstest.New(t, skillstest.WithoutExtension())
	mc := connectedManagedTestClient(t, fx.URL())
	entries, _, _, err := mc.ListSkillsCaptured(context.Background())
	require.ErrorIs(t, err, skills.ErrNotServed)
	assert.Empty(t, entries)
	assert.Zero(t, fx.Count("skills/list"))
}

// A hot-reloaded expose_skills: false must stop skill requests on the live
// connection, and removing it must allow them again, without a reconnect.
func TestManagedSetConfigPushesExposeSkills(t *testing.T) {
	fx := skillstest.New(t)
	fx.AddSkill(skillstest.Skill{Path: "pdf"})
	mc := connectedManagedTestClient(t, fx.URL())

	off := false
	excluded := *mc.GetConfig()
	excluded.ExposeSkills = &off
	mc.SetConfig(&excluded)

	entries, _, _, err := mc.ListSkillsCaptured(context.Background())
	require.ErrorIs(t, err, skills.ErrNotServed)
	assert.Empty(t, entries)
	assert.Zero(t, fx.Count("skills/list"), "an excluded server is not asked for skills")

	included := excluded
	included.ExposeSkills = nil
	mc.SetConfig(&included)

	entries, _, _, err = mc.ListSkillsCaptured(context.Background())
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

// Spec 139 FR-017: the skills-announced hook runs inside the core client's
// Connect with the core mutex held; a Disconnect holding the managed mutex
// meanwhile (and waiting for the core one) must not deadlock with it.
func TestSkillsAnnouncedHookDoesNotDeadlockWithDisconnect(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	fx := skillstest.New(t)
	cfg := &config.ServerConfig{Name: "skills-server", Protocol: "streamable-http", URL: fx.URL(), Enabled: true}
	mc, err := NewClient("skills-client", cfg, zap.NewNop(), nil, nil, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	disconnected := make(chan struct{})
	var called, held bool
	mc.SetSkillsAnnouncedHook(func(string) error {
		called = true
		go func() { _ = mc.Disconnect(); close(disconnected) }()
		// Wait until Disconnect holds (or waits for) the managed mutex.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if !mc.mu.TryRLock() {
				held = true
				break
			}
			mc.mu.RUnlock()
			time.Sleep(time.Millisecond)
		}
		return nil
	})
	done := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mc.Connect(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Connect deadlocked with Disconnect through the skills-announced hook")
	}
	select {
	case <-disconnected:
	case <-time.After(10 * time.Second):
		t.Fatal("Disconnect never finished")
	}
	require.True(t, called, "the handshake ran the hook")
	require.True(t, held, "Disconnect held the managed mutex while the hook ran")
}

// The core client runs the hook with its own mutex held, and Disconnect takes
// mc.mu before that mutex: the hook must complete while mc.mu is held.
func TestSkillsAnnouncedHookTakesNoManagedLock(t *testing.T) {
	mc := newTestDisconnectedClient(t)
	var called bool
	mc.SetSkillsAnnouncedHook(func(string) error { called = true; return nil })
	mc.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- mc.runSkillsAnnouncedHook("x") }()
	select {
	case err := <-done:
		mc.mu.Unlock()
		require.NoError(t, err)
		assert.True(t, called)
	case <-time.After(2 * time.Second):
		mc.mu.Unlock()
		t.Fatal("the skills-announced hook waited for the managed mutex")
	}
}
