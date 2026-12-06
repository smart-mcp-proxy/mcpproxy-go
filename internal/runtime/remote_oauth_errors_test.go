package runtime

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
)

func TestRemoteOAuthErrorStatus(t *testing.T) {
	cases := []struct {
		err    error
		code   string
		status int
	}{
		{ErrRemoteDisabled, "remote_disabled", http.StatusNotFound},
		{ErrNoRemoteProfile, "no_remote_profile", http.StatusConflict},
		{&RemoteIneligibleError{ClientID: "a", Reason: RemoteIneligibleRemoteOff}, "remote_allow_remote_off", http.StatusConflict},
		{&RemoteClientExistsError{ClientID: "a"}, "client_exists", http.StatusConflict},
		{&RemoteClientNotFoundError{ClientID: "a"}, "client_not_found", http.StatusNotFound},
		{fmt.Errorf("wrap: %w", mcplogin.ErrRequestNotFound), "request_not_found", http.StatusNotFound},
		{ErrRemoteWrongCode, "wrong_code", http.StatusUnprocessableEntity},
		{ErrRemoteTooManyWrongCodes, "too_many_wrong_codes", http.StatusTooManyRequests},
		{&ValidationError{Field: "client_id", Message: "x"}, "invalid_client_id", http.StatusUnprocessableEntity},
		{mcplogin.ErrAlreadyDecided, "already_decided", http.StatusConflict},
	}
	for _, c := range cases {
		code, status, ok := RemoteOAuthErrorStatus(c.err)
		assert.True(t, ok, c.err.Error())
		assert.Equal(t, c.code, code, c.err.Error())
		assert.Equal(t, c.status, status, c.err.Error())
	}
	_, _, ok := RemoteOAuthErrorStatus(fmt.Errorf("disk on fire"))
	assert.False(t, ok)
}
