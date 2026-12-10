package services

import (
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Before the first Apply the supervisor knows no service, so it cannot say a
// server's helper is running: a server with depends_on waits (without a
// problem) instead of connecting, and one without depends_on is not held
// (#2221).
func TestWaitFor_BeforeTheFirstApply(t *testing.T) {
	s := New(Options{})
	t.Cleanup(func() { s.Apply(&config.Config{}) })

	w := s.WaitFor([]string{"searxng"})
	if w == nil {
		t.Fatal("a server with depends_on connected before the services were started")
	}
	if w.Problem {
		t.Errorf("waiting for the first config is not a problem: %+v", w)
	}
	if w.Service != "searxng" {
		t.Errorf("the wait names %q, want the server's service", w.Service)
	}
	if w := s.WaitFor(nil); w != nil {
		t.Errorf("a server without depends_on waits: %+v", w)
	}
	if w := s.WaitFor([]string{""}); w != nil {
		t.Errorf("an empty depends_on entry names no service: %+v", w)
	}
}
