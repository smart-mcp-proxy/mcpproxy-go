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

// LoginOptions are what the caller of one login asks of it (GH #2282).
// The zero value is today's login.
type LoginOptions struct {
	// NoBrowser: open no browser for this login and return the URL to open
	// by hand. It only ever suppresses: a headless process (HEADLESS) opens
	// none whatever the login asks.
	NoBrowser bool
}

// errNoBrowserRequested is the browser error of a login that asked for no
// browser. It names no failure: nothing was tried.
const errNoBrowserRequested = "no browser opened: the login asked for none (--no-browser). Open the auth_url manually."

// errHeadless is the browser error under HEADLESS.
const errHeadless = "HEADLESS mode - browser not opened"

// browserSuppressedError is openBrowser's refusal under HEADLESS or a
// no-browser login: nothing was tried, so it is no failure to warn about.
type browserSuppressedError struct{ reason string }

func (e *browserSuppressedError) Error() string { return e.reason }

// isBrowserSuppressed reports whether err is a suppressed launch.
func isBrowserSuppressed(err error) bool {
	var s *browserSuppressedError
	return errors.As(err, &s)
}

// logBrowserNotOpened logs a launch that did not happen: Info when it was
// suppressed on purpose, Warn when it failed.
func (c *Client) logBrowserNotOpened(authURL string, err error) {
	if isBrowserSuppressed(err) {
		c.logger.Info("Not opening a browser for this login; open the URL manually",
			zap.String("server", c.config.Name),
			zap.String("reason", err.Error()),
			zap.String("url", logSafeAuthURL(authURL)))
		return
	}
	c.logger.Warn("Failed to open browser automatically, please open manually",
		zap.String("server", c.config.Name),
		zap.String("url", logSafeAuthURL(authURL)),
		logSafeErrorField(err))
}

// SetNoBrowser makes this client open no browser (GH #2282). For the
// transient client of one login only.
func (c *Client) SetNoBrowser(v bool) { c.noBrowser.Store(v) }

// SetAuthURLPrinter sets where a flow that opened no browser reports the
// full authorization URL (see Client.authURLPrinter). Set before the flow.
func (c *Client) SetAuthURLPrinter(fn func(authURL string)) { c.authURLPrinter = fn }

// printAuthURLForManualOpen tells the user to open authURL by hand: the full
// URL through the printer when one is set, else the redacted line on stdout.
func (c *Client) printAuthURLForManualOpen(authURL string) {
	if c.authURLPrinter != nil {
		c.authURLPrinter(authURL)
		return
	}
	fmt.Printf("Please open the following URL in your browser: %s\n", logSafeAuthURL(authURL))
}

// browserSuppressed returns why no browser may open for this client, or ""
// when one may: HEADLESS in the process environment, or a login that asked
// for none.
func (c *Client) browserSuppressed(opts LoginOptions) string {
	if os.Getenv("HEADLESS") != "" {
		return errHeadless
	}
	if opts.NoBrowser || c.noBrowser.Load() {
		return errNoBrowserRequested
	}
	return ""
}

// OpenSignInURL opens a sign-in page the upstream asked the user to visit
// (a URL-mode elicitation) in the default browser, only when IsSignInURL
// accepts it: the URL comes from the upstream, and the OS handler would also
// run file: or custom-scheme URLs. HEADLESS opens nothing.
func (c *Client) OpenSignInURL(rawURL string) error {
	return c.OpenSignInURLWithOptions(rawURL, LoginOptions{})
}

// OpenSignInURLWithOptions is OpenSignInURL for one login's options: with
// NoBrowser it opens nothing (GH #2282).
func (c *Client) OpenSignInURLWithOptions(rawURL string, opts LoginOptions) error {
	if !IsSignInURL(rawURL) {
		return fmt.Errorf("refusing to open sign-in URL: only https, or http to this machine, without user info")
	}
	if reason := c.browserSuppressed(opts); reason != "" {
		return &browserSuppressedError{reason: reason}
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

// BrowserLauncherAvailable reports whether openBrowser has a launcher to
// run on this host: Linux needs xdg-open on PATH. For tests that assert a
// launch through the browser-start test hook.
func BrowserLauncherAvailable() bool {
	switch runtime.GOOS {
	case osWindows, osDarwin:
		return true
	case osLinux:
		_, err := exec.LookPath("xdg-open")
		return err == nil
	default:
		return false
	}
}

// openBrowser attempts to open the OAuth URL in the default browser
//
// Every browser launch goes through here, so HEADLESS and a login that asked
// for no browser are honoured on every path (GH #2282: the standalone
// `auth login` flow used to open one under HEADLESS).
func (c *Client) openBrowser(authURL string) error {
	if reason := c.browserSuppressed(LoginOptions{}); reason != "" {
		return &browserSuppressedError{reason: reason}
	}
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
