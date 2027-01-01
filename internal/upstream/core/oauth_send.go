package core

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/client/transport"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
)

// markSend marks the request h is about to make (Spec 135 plan D0): what it is
// for, its endpoint, and the credentials it may carry, which are h's client,
// the credentials in oauth.extra_params, and more. oauth.GuardedTransport
// refuses anything else.
func (c *Client) markSend(ctx context.Context, h *transport.OAuthHandler, op oauth.SendOp, endpoint string, more ...oauth.SentCredential) context.Context {
	if c.config.OAuth != nil {
		more = append(more, oauth.ExtraParamSentCredentials(c.config.OAuth.ExtraParams)...)
	}
	return oauth.WithTokenSend(ctx, op, endpoint, h.GetClientID(), h.GetClientSecret(), more...)
}

// registerOAuthClient runs Dynamic Client Registration as a marked request.
func (c *Client) registerOAuthClient(ctx context.Context, h *transport.OAuthHandler) error {
	meta, err := h.GetServerMetadata(ctx)
	if err != nil {
		return fmt.Errorf("failed to get server metadata: %w", err)
	}
	return h.RegisterClient(oauth.WithSendContext(ctx, oauth.SendContext{Op: oauth.SendRegister, Endpoint: meta.RegistrationEndpoint}), "mcpproxy-go")
}

// checkAuthorizationURL holds the final authorization URL to the metadata and
// the client of this flow, before the probe or the browser gets it.
func (c *Client) checkAuthorizationURL(authURL string, h *transport.OAuthHandler, exp oauth.IssuerExpectation, extraParams map[string]string) error {
	clientID := h.GetClientID()
	for k, v := range extraParams {
		if strings.EqualFold(k, "client_id") {
			clientID = v
		}
	}
	return oauth.CheckAuthorizationURL(authURL, exp.AuthorizationEndpoint, clientID)
}

// markIfRefused marks a refresh the guard refused as one that sent nothing.
func markIfRefused(err error) error {
	var refused *oauth.SendRefusedError
	if errors.As(err, &refused) {
		return oauth.MarkRefreshNotSent(err)
	}
	return err
}
