package core

import (
	"sync/atomic"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logrelay"
)

// connLogs is the log relay state of one upstream connection (GH #1968):
// the calls in flight on it whose MCP client sessions receive its
// notifications/message, its rate budget, and whether client headers were
// forwarded on it. Each connection gets a state of its own, and a message is
// only ever handed to the registry of the connection it arrived on, so no
// message, registration or budget crosses a reconnect, however a callback or
// a call is delayed.
type connLogs struct {
	conn *client.Client
	reg  logrelay.Registry
	// headersForwarded is set once a call on this connection carried
	// forwarded client headers, or the policy named any when a message
	// arrived. From then on the connection forwards no log message: each
	// caller may reach the upstream as a different identity, and a message
	// queued for one caller may arrive late.
	headersForwarded atomic.Bool
}

// beginConnLogs gives the connection of cl a fresh log relay state, once it
// is up. The state of the connection it replaces is cleared.
func (c *Client) beginConnLogs(cl *client.Client) {
	st := &connLogs{conn: cl}
	// Asked before every send: a dispatch already under way stops at once
	// when the connection starts forwarding client headers.
	st.reg.Gate = func() bool { return st.forwarding(c) }
	if old := c.logs.Swap(st); old != nil {
		old.reg.Clear()
	}
}

// forwarding reports whether st's connection may still forward log
// messages, and records the stop when the header policy names headers now.
func (st *connLogs) forwarding(c *Client) bool {
	if c.forwardsClientHeaders() {
		st.headersForwarded.Store(true)
	}
	return !st.headersForwarded.Load()
}

// endConnLogs ends the current connection's log relay state, first thing in
// its teardown: its calls get nothing more and new calls do not register.
func (c *Client) endConnLogs() {
	if old := c.logs.Swap(nil); old != nil {
		old.reg.Clear()
	}
}

// logsOf returns the log relay state of cl's connection, or nil when cl is
// not the current connection.
func (c *Client) logsOf(cl *client.Client) *connLogs {
	st := c.logs.Load()
	if cl == nil || st == nil || st.conn != cl {
		return nil
	}
	return st
}

// dispatchLog forwards one notifications/message that arrived on the
// connection of from to the sessions calling this server on it. The
// header-forwarding rule is checked again here, so a policy that starts
// forwarding while calls are in flight stops them getting messages at once,
// and for the rest of the connection.
func (c *Client) dispatchLog(from *client.Client, n mcp.JSONRPCNotification) {
	st := c.logsOf(from)
	if st == nil {
		return
	}
	if !st.forwarding(c) {
		return
	}
	st.reg.Dispatch(n)
}
