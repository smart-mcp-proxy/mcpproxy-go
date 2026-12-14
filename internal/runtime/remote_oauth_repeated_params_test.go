package runtime

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// RFC 6749 §3.1: a remote authorization request with a repeated parameter is
// refused and creates no sign-in request. A repeated client_id or
// redirect_uri gets no redirect; any other repeated parameter is sent back to
// the registered callback with an error, as other malformed requests are.
func TestRemoteOAuth_AuthorizeRefusesRepeatedParameters(t *testing.T) {
	h := newRemoteHarness(t)
	_, err := h.svc.CreateClient(context.Background(), h.admin(), "chatgpt", "ChatGPT", "dot-readonly")
	require.NoError(t, err)
	reg := h.register()
	begin := func(repeated string) (*RemoteAuthorizeResult, *AuthorizeError) {
		return h.svc.BeginAuthorization(RemoteAuthorizeInput{
			RegistrationID: reg, RedirectURI: remoteRedirectT, State: "st-1", CodeChallenge: remoteChallenge(),
			Method: "S256", Resource: remoteOriginT + "/mcp/oauth/chatgpt", ResponseType: "code",
			Repeated: repeated,
		})
	}

	for _, p := range []string{"client_id", "redirect_uri"} {
		res, aerr := begin(p)
		require.Nil(t, res, p)
		require.NotNil(t, aerr, p)
		require.Equal(t, AuthorizeNoRedirect, aerr.Kind, p)
		require.Equal(t, p+" must not be repeated", aerr.Description, p)
	}
	for p, code := range map[string]string{
		"state": "invalid_request", "response_type": "invalid_request", "code_challenge": "invalid_request",
		"code_challenge_method": "invalid_request", "resource": "invalid_target",
	} {
		res, aerr := begin(p)
		require.Nil(t, res, p)
		require.NotNil(t, aerr, p)
		require.Equal(t, AuthorizeRedirect, aerr.Kind, p)
		require.Equal(t, code, aerr.Code, p)
		require.Equal(t, remoteRedirectT, aerr.RedirectURI, p)
		if p == "state" {
			// A repeated state is not echoed: the client could not tell
			// which of its values came back.
			require.Empty(t, aerr.State, p)
		} else {
			require.Equal(t, "st-1", aerr.State, p)
		}
	}
	require.Empty(t, h.svc.existingRequests().ListPending(), "no sign-in request was created")

	// Each parameter once: the request is created.
	res, aerr := begin("")
	require.Nil(t, aerr)
	require.NotNil(t, res)
}
