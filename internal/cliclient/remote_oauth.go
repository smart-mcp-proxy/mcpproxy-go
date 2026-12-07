package cliclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// ResetRemoteOAuth calls POST /api/v1/oauth/remote/reset (Spec 145 FR-025a):
// the core forgets that remote mode was used. Refused (409) while remote mode
// is on.
func (c *Client) ResetRemoteOAuth(ctx context.Context) error {
	resp, err := c.DoRaw(ctx, http.MethodPost, "/api/v1/oauth/remote/reset", nil)
	if err != nil {
		return fmt.Errorf("failed to call the remote-mode reset: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("failed to read response: %w", err)
	}
	var env struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}
	jsonErr := json.Unmarshal(body, &env)
	if resp.StatusCode == http.StatusOK && jsonErr == nil && env.Success {
		return nil
	}
	msg := env.Error
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return &APIError{Message: fmt.Sprintf("%s (HTTP %d)", msg, resp.StatusCode)}
}
