//go:build !nogui && !headless && !linux

package tray

import (
	"fmt"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestSignInPrompt(t *testing.T) {
	title, msg := signInPrompt("docs", "", "https://auth.example.com:8443/start?x=1")
	if title != "Sign in to docs" {
		t.Errorf("title = %q", title)
	}
	want := "docs needs you to sign in before mcpproxy can connect and discover its tools.\n\n" +
		signInButton + " opens a page on auth.example.com:8443:\nhttps://auth.example.com:8443/start?x=1"
	if msg != want {
		t.Errorf("message = %q, want %q", msg, want)
	}

	_, msg = signInPrompt("docs", "Connect your account.", "not a url")
	if want := "Connect your account.\n\n" + signInButton + " opens this page:\nnot a url"; msg != want {
		t.Errorf("message = %q, want %q", msg, want)
	}
}

func TestHandleOAuthLogin_SignInURL(t *testing.T) {
	const page = "https://auth.example.com/start"
	for _, tc := range []struct {
		name      string
		health    map[string]interface{}
		answer    bool
		wantAsked bool
		wantLogin [][2]string
	}{
		{"oauth server is not asked", map[string]interface{}{"action": "login"}, false, false, [][2]string{{"srv", ""}}},
		{"confirmed sends the url back", map[string]interface{}{"action": "login", "sign_in_url": page}, true, true, [][2]string{{"srv", page}}},
		{"cancelled sends nothing", map[string]interface{}{"action": "login", "sign_in_url": page}, false, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := NewMockServer()
			server.allServers = []map[string]interface{}{{"name": "srv", "health": tc.health}}
			logger := zap.NewNop().Sugar()
			app := &App{server: server, logger: logger, stateManager: NewServerStateManager(server, logger)}

			asked := false
			orig := confirmSignIn
			defer func() { confirmSignIn = orig }()
			confirmSignIn = func(_, message string) bool {
				asked = true
				if want := signInButton + " opens a page on auth.example.com:\n" + page; !strings.Contains(message, want) {
					t.Errorf("prompt %q lacks %q", message, want)
				}
				return tc.answer
			}

			if err := app.handleOAuthLogin("srv"); err != nil {
				t.Fatal(err)
			}
			if asked != tc.wantAsked {
				t.Errorf("asked = %v, want %v", asked, tc.wantAsked)
			}
			if got, want := fmt.Sprint(server.logins), fmt.Sprint(tc.wantLogin); got != want {
				t.Errorf("logins = %s, want %s", got, want)
			}
		})
	}
}
