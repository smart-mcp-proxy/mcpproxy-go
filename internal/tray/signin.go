//go:build !nogui && !headless && !linux

package tray

import (
	"fmt"
	"net/url"
)

// confirmSignIn shows the prompt in a native dialog and reports whether the
// user chose Log in. A variable so tests can answer it.
var confirmSignIn = showSignInDialog

// signInPrompt is the Web UI's SignInPanel wording for a server's own sign-in
// page: the server's message, then the host and the full URL the dialog's
// confirm button (signInButton, per platform) opens.
func signInPrompt(serverName, detail, signInURL string) (title, message string) {
	title = fmt.Sprintf("Sign in to %s", serverName)
	if detail == "" {
		detail = fmt.Sprintf("%s needs you to sign in before mcpproxy can connect and discover its tools.", serverName)
	}
	where := signInButton + " opens this page:"
	if u, err := url.Parse(signInURL); err == nil && u.Host != "" {
		where = fmt.Sprintf("%s opens a page on %s:", signInButton, u.Host)
	}
	return title, fmt.Sprintf("%s\n\n%s\n%s", detail, where, signInURL)
}
