package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestFixtureAlive_DetectsSelfExit guards the FR-010 retry-restore path: a
// driver-owned fixture that dies on its own must read as not-alive once reaped,
// otherwise prepareRetry never restarts it and retries keep hitting a dead port.
func TestFixtureAlive_DetectsSelfExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("gate fixtures run on ubuntu-latest; liveness probe uses a POSIX shell")
	}
	logPath := filepath.Join(t.TempDir(), "fx.log")
	f, err := startFixture("selfexit", "/bin/sh", []string{"-c", "exit 0"}, 0, logPath)
	if err != nil {
		t.Fatalf("startFixture: %v", err)
	}
	select {
	case <-f.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture did not exit/reap within 5s")
	}
	if f.alive() {
		t.Error("alive() must be false after the process self-exits and is reaped")
	}
}

// TestFixtureAlive_TrueUntilKilled confirms alive() stays true while the
// process runs and flips to false after kill() reaps it.
func TestFixtureAlive_TrueUntilKilled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("gate fixtures run on ubuntu-latest; liveness probe uses a POSIX shell")
	}
	logPath := filepath.Join(t.TempDir(), "fx.log")
	f, err := startFixture("longrun", "/bin/sh", []string{"-c", "sleep 30"}, 0, logPath)
	if err != nil {
		t.Fatalf("startFixture: %v", err)
	}
	if !f.alive() {
		t.Fatal("alive() must be true while the process runs")
	}
	f.kill()
	if f.alive() {
		t.Error("alive() must be false after kill()")
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Errorf("fixture log missing after run: %v", err)
	}
}

func TestCompleteOAuthFlow_ErrorsDoNotCarryTheCode(t *testing.T) {
	const code = "echoed-authorization-code"

	// Keep the unreachable-callback listener bound for the lifetime of the test
	// and immediately drop accepted connections so another server cannot reuse
	// the port and divert this subtest onto the HTTP status branch (issue #2413).
	dropLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = dropLn.Close() })
	go func() {
		for {
			conn, err := dropLn.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "refused", http.StatusBadRequest)
	}))
	defer failing.Close()

	cases := map[string]string{
		"callback refuses":              failing.URL + "/oauth/callback?code=" + code,
		"callback unreachable":          "http://" + dropLn.Addr().String() + "/oauth/callback?code=" + code,
		"malformed location":            "http://127.0.0.1:1/oauth/callback?code=" + code + "\x7f",
		"malformed location with quote": "http://127.0.0.1:1/oauth/callback?a=\"&code=" + code + "\x7f",
	}

	for name, location := range cases {
		t.Run(name, func(t *testing.T) {
			idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", location)
				w.WriteHeader(http.StatusFound)
			}))
			defer idp.Close()

			err := completeOAuthFlow(context.Background(), idp.URL+"/authorize?response_type=code")
			if err == nil {
				t.Fatal("expected an error")
			}
			if strings.Contains(err.Error(), code) {
				t.Errorf("the error carries the authorization code: %v", err)
			}
		})
	}
}

func TestCompleteOAuthFlow_PreservesContextCanceledUnwrap(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := completeOAuthFlow(ctx, "http://127.0.0.1:1/authorize?code=SECRET_CODE_999")
	if err == nil {
		t.Fatal("expected error for canceled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected errors.Is(err, context.Canceled), got %v", err)
	}
	if strings.Contains(err.Error(), "SECRET_CODE_999") {
		t.Fatalf("expected query secret to be stripped from error, got %q", err.Error())
	}
}

func TestStripQueryFromError_EscapedQuoteInQuotedURL(t *testing.T) {
	msg := `parse "http://127.0.0.1:1/oauth/callback?a=\"&code=SECRET_CODE_999\x7f": net/url: invalid control character in URL`
	got := stripQueryFromError(msg)
	if strings.Contains(got, "SECRET_CODE_999") {
		t.Fatalf("stripQueryFromError leaked code after escaped quote: %q", got)
	}
	if !strings.HasSuffix(got, `": net/url: invalid control character in URL`) {
		t.Fatalf("stripQueryFromError lost trailing context: %q", got)
	}
}

func TestStripQueryFromError_UnquotedQueryWithSpaces(t *testing.T) {
	msg := "malformed Location http://127.0.0.1:1/oauth/callback?note=hello world&code=FAKE_CODE"
	got := stripQueryFromError(msg)
	if strings.Contains(got, "FAKE_CODE") {
		t.Fatalf("stripQueryFromError leaked code after space in unquoted URL: %q", got)
	}
	if got != "malformed Location http://127.0.0.1:1/oauth/callback?<redacted>" {
		t.Fatalf("unexpected redacted output: %q", got)
	}
}

func TestStripQueryFromError_QuotedURLWithSpaceBeforeQuery(t *testing.T) {
	msg := `parse "/bad%ZZ path?note=hello world&state=FAKE_STATE": invalid URL escape "%ZZ"`
	got := stripQueryFromError(msg)
	if strings.Contains(got, "FAKE_STATE") {
		t.Fatalf("stripQueryFromError leaked state in quoted URL with space in path: %q", got)
	}
	if !strings.HasSuffix(got, `": invalid URL escape "%ZZ"`) {
		t.Fatalf("stripQueryFromError lost trailing context: %q", got)
	}
}

func TestStripQueryFromError_UnquotedURLWithQuoteAndBareCR(t *testing.T) {
	t.Run("literal quote before query in unquoted Location", func(t *testing.T) {
		msg := `malformed Location http://127.0.0.1:1/cb"x?note=x"&code=FAKE_CODE`
		got := stripQueryFromError(msg)
		if strings.Contains(got, "FAKE_CODE") {
			t.Fatalf("stripQueryFromError leaked code after literal quotes in unquoted URL: %q", got)
		}
		if strings.Contains(got, "note=x") {
			t.Fatalf("stripQueryFromError leaked query parameter in unquoted URL: %q", got)
		}
	})

	t.Run("bare CR in unquoted URL query", func(t *testing.T) {
		msg := "malformed Location http://127.0.0.1:1/oauth/callback?note=a\r&code=FAKE_CODE"
		got := stripQueryFromError(msg)
		if strings.Contains(got, "FAKE_CODE") {
			t.Fatalf("stripQueryFromError leaked code after bare CR in unquoted URL: %q", got)
		}
		if strings.Contains(got, "note=a") {
			t.Fatalf("stripQueryFromError leaked query parameter before bare CR in unquoted URL: %q", got)
		}
	})

	t.Run("CRLF terminates unquoted URL query", func(t *testing.T) {
		msg := "malformed Location http://127.0.0.1:1/oauth/callback?note=a&code=FAKE_CODE\r\ntrailing context"
		got := stripQueryFromError(msg)
		want := "malformed Location http://127.0.0.1:1/oauth/callback?<redacted>\r\ntrailing context"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("quote after whitespace inside unquoted URL redacts to end of line", func(t *testing.T) {
		msg := "Location: http://localhost/cb\"x \"y?a=b\"&code=FAKE\x7f"
		got := stripQueryFromError(msg)
		want := `Location: http://localhost/cb"x "y?<redacted>`
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("mixed quoting redacts to the end of the message", func(t *testing.T) {
		for msg, want := range map[string]string{
			"Location: /cb\"x\"y \"/next?a=b\n&code=FAKE\"":                "Location: /cb\"x\"y \"/next?<redacted>",
			"Location: /cb\"x\"y \"/next\n/more?a=b\n&code=FAKE\"":         "Location: /cb\"x\"y \"/next\n/more?<redacted>",
			"Location: /cb\"x \"y?a=b\"&code=FAKE\nparse \"/ok?k=S\": err": "Location: /cb\"x \"y?<redacted>",
		} {
			if got := stripQueryFromError(msg); got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		}
	})
}

func TestStripQueryFromError_BackslashBeforeQueryInQuotedURL(t *testing.T) {
	t.Run("single backslash before query", func(t *testing.T) {
		msg := "Location: \"http://localhost/cb\\?code=FAKE\x7f\""
		got := stripQueryFromError(msg)
		want := `Location: "http://localhost/cb\?<redacted>"`
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("escaped backslash before query", func(t *testing.T) {
		msg := "Location: \"http://localhost/cb\\\\?code=FAKE\x7f\""
		got := stripQueryFromError(msg)
		want := `Location: "http://localhost/cb\\?<redacted>"`
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("escaped quote and trailing escaped backslash inside query", func(t *testing.T) {
		msg := "parse \"http://localhost/cb?a=\\\"&code=FAKE\\\\\": trailing"
		got := stripQueryFromError(msg)
		want := `parse "http://localhost/cb?<redacted>": trailing`
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

func TestStripQueryFromError_ManyQuotedURLsOutput(t *testing.T) {
	const count = 20000
	var sb strings.Builder
	for i := 0; i < count; i++ {
		if i > 0 {
			sb.WriteString("; ")
		}
		sb.WriteString(`parse "http://127.0.0.1:1/cb?a=\"&code=SECRET_CODE_999": err`)
	}
	got := stripQueryFromError(sb.String())
	if strings.Contains(got, "SECRET_CODE_999") {
		t.Fatal("stripQueryFromError leaked code in multi-URL input")
	}
	if strings.Count(got, "?<redacted>") != count {
		t.Fatalf("expected %d redacted queries, got %d", count, strings.Count(got, "?<redacted>"))
	}
}
