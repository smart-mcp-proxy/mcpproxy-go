package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"go.uber.org/zap"
)

// OpenSignInURL opens a sign-in page the upstream asked the user to visit
// (a URL-mode elicitation) in the default browser, only when IsSignInURL
// accepts it: the URL comes from the upstream, and the OS handler would also
// run file: or custom-scheme URLs. HEADLESS opens nothing.
func (c *Client) OpenSignInURL(rawURL string) error {
	if !IsSignInURL(rawURL) {
		return fmt.Errorf("refusing to open sign-in URL: only https, or http to this machine, without user info")
	}
	if os.Getenv("HEADLESS") != "" {
		return fmt.Errorf("HEADLESS mode - browser not opened")
	}
	return c.openBrowser(rawURL)
}

// ErrSignInNotConfirmed: a server's own sign-in URL is opened only for a
// caller that echoes it back, having shown it to the user. The error text
// carries the URL to show.
var ErrSignInNotConfirmed = errors.New("sign-in URL not confirmed")

// MaxSignInURLLength is the longest sign-in URL mcpproxy opens, in bytes:
// nginx's default request-line buffer (large_client_header_buffers 8k), so a
// longer URL fails at most servers anyway, and every surface that shows the
// URL in full before opening it stays on screen.
const MaxSignInURLLength = 8192

// IsSignInURL reports whether rawURL is an upstream-provided sign-in URL
// mcpproxy will open: absolute https with a host, or http to a loopback host
// only. Refused, because what the user is shown would not be where it goes:
// user info (https://github.com@evil.example/ reads as GitHub but opens
// evil.example), anything outside printable ASCII (control characters, bidi
// overrides, look-alike letters; an internationalized domain comes as
// Punycode), an invalid port or an IPv6 zone, which browsers reject. Also
// refused: a URL longer than MaxSignInURLLength.
func IsSignInURL(rawURL string) bool {
	if len(rawURL) > MaxSignInURLLength {
		return false
	}
	for i := 0; i < len(rawURL); i++ {
		if rawURL[i] <= ' ' || rawURL[i] > '~' {
			return false
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.User != nil || u.Hostname() == "" || strings.Contains(u.Host, "%") {
		return false
	}
	// url.Parse decodes a percent-encoded host (%D0%B0pple.com becomes a
	// Cyrillic look-alike): the host shown must be the ASCII the URL spells.
	for i := 0; i < len(u.Host); i++ {
		if u.Host[i] <= ' ' || u.Host[i] > '~' {
			return false
		}
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		host := u.Hostname()
		ip := net.ParseIP(host)
		return host == "localhost" || (ip != nil && ip.IsLoopback())
	}
	return false
}

// openBrowser attempts to open the OAuth URL in the default browser
func (c *Client) openBrowser(authURL string) error {
	var cmd string
	var args []string

	switch runtime.GOOS {
	case osWindows:
		cmd = "rundll32"
		args = []string{"url.dll,FileProtocolHandler", authURL}
	case osDarwin:
		cmd = "open"
		args = []string{authURL}
	case osLinux:
		// Always attempt xdg-open, but warn when no GUI/session indicators are found.
		if !c.hasGUIEnvironment() {
			c.logger.Warn("No GUI session detected - attempting to launch browser anyway. If nothing appears, copy/paste the URL manually.",
				zap.String("server", c.config.Name))
		}

		if _, err := exec.LookPath("xdg-open"); err != nil {
			return fmt.Errorf("xdg-open not found in PATH: %w", err)
		}

		cmd = "xdg-open"
		args = []string{authURL}
	default:
		return fmt.Errorf("unsupported operating system: %s", runtime.GOOS)
	}

	// Spec 116 PR4 (FR-025b): the browser launch is an admitted section of
	// the instance's gate, so a retired instance opens no login page. The
	// code exchange and token write it would lead to are gated separately
	// (the OAuth HTTP client runs on the instance transport).
	release, err := c.Gate().Admit(context.Background())
	if err != nil {
		return fmt.Errorf("browser launch refused: %w", err)
	}
	defer release()
	if hook := browserBeforeStart; hook != nil {
		hook()
	}
	execCmd := exec.Command(cmd, args...)
	observeLaunch(c.config.Name, "browser")
	if fn := browserStartOverride.Load(); fn != nil {
		return (*fn)(execCmd)
	}
	return browserStart(execCmd)
}

// browserStartOverride replaces browserStart for tests outside this package
// (SetBrowserStartForTest). Nil in production.
var browserStartOverride atomic.Pointer[func(*exec.Cmd) error]

// SetBrowserStartForTest makes the OAuth browser launch call fn instead of
// starting a browser, and returns a restore func. Test-only.
func SetBrowserStartForTest(fn func(*exec.Cmd) error) (restore func()) {
	prev := browserStartOverride.Swap(&fn)
	return func() { browserStartOverride.Store(prev) }
}

// browserStart starts the browser command. A test seam: tests replace it so
// no real browser opens. Production starts the command.
var browserStart = func(cmd *exec.Cmd) error { return cmd.Start() }

// browserBeforeStart is a test seam run inside the admitted section, before
// the browser command starts. Nil in production.
var browserBeforeStart func()

// hasGUIEnvironment checks if a GUI environment is available on Linux
func (c *Client) hasGUIEnvironment() bool {
	// Check for common environment variables that indicate GUI
	envVars := []string{"DISPLAY", "WAYLAND_DISPLAY", "XDG_SESSION_TYPE"}

	for _, envVar := range envVars {
		if value := os.Getenv(envVar); value != "" {
			return true
		}
	}

	return false
}

// isDeferOAuthForTray checks if OAuth should be deferred to prevent tray UI blocking.
// It accepts a context to check if this is a manual OAuth flow triggered by 'auth login' CLI command.
func (c *Client) isDeferOAuthForTray(ctx context.Context) bool {
	// CRITICAL FIX: Never defer manual OAuth flows triggered by 'auth login' CLI command
	// This fixes issue #155 where 'mcpproxy auth login' doesn't open browser windows
	if c.isManualOAuthFlow(ctx) {
		c.logger.Info("🎯 Manual OAuth flow detected (auth login command) - NOT deferring",
			zap.String("server", c.config.Name))
		return false
	}

	// Check if we're in tray mode by looking for tray-specific environment or configuration
	// During initial server startup, we should defer OAuth to prevent blocking the tray UI

	tokenManager := oauth.GetTokenStoreManager()
	if tokenManager == nil {
		return false
	}

	// If OAuth has been recently attempted (within last 5 minutes), don't defer
	// This allows manual retry flows to work
	if tokenManager.HasRecentOAuthCompletionBound(c.config.Name, c.CredentialBinding()) {
		c.logger.Debug("OAuth recently attempted - allowing manual flow",
			zap.String("server", c.config.Name))
		return false
	}

	// Check if this is an automatic retry vs manual trigger
	// Defer only during automatic connection attempts to prevent UI blocking
	// Manual OAuth flows (triggered via tray menu) should proceed immediately

	c.logger.Debug("Deferring OAuth during automatic connection attempt",
		zap.String("server", c.config.Name))
	return true
}
