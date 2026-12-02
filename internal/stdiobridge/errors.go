package stdiobridge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

// JSON-RPC error codes.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
)

// Fixed messages of the contract (specs/141-stdio-command/contracts/cli.md).
// Every one of them is checked against the credential at startup (FR-004), so
// a frame built only from them can never contain it.
const (
	msgParseError              = "Parse error"
	msgInvalidRequest          = "Invalid Request"
	msgBatch                   = "Batches are not supported"
	msgMethodNotFound          = "Method not found"
	msgInitializeFirst         = "mcpproxy stdio: send initialize first"
	msgAlreadyInitialized      = "mcpproxy stdio: already initialized"
	msgReservedID              = "mcpproxy stdio: request ids starting with mcpproxy-stdio- are reserved"
	msgCredentialInBody        = "mcpproxy stdio: the request contained the credential and was not sent"
	msgWithheld                = "mcpproxy stdio: the response was withheld because it contained the credential"
	msgWithheldLine            = "mcpproxy stdio: a message was withheld because it contained the credential"
	msgUnsupportedVersion      = "mcpproxy stdio: the core selected an unsupported protocol version"
	msgScopedUnsupported       = "mcpproxy stdio: this MCPProxy cannot enforce a scoped credential; upgrade it"
	msgProgressTooLarge        = "mcpproxy stdio: progress token too large"
	msgTooManyServerReqs       = "mcpproxy stdio: too many outstanding server requests"
	msgTooManyPending          = "mcpproxy stdio: too many pending requests; retry later"
	msgCancelledEarlier        = "mcpproxy stdio: this request id was cancelled earlier in this session; use another id"
	msgUncertain               = "Connection to MCPProxy lost; the request may have been processed."
	msgNotDelivered            = "MCPProxy restarted while the request was being sent; it was not delivered."
	msgRefusedPrefix           = "MCPProxy refused the request (HTTP "
	msgRefusalWithheld         = "(refusal text withheld)"
	msgSessionStartPrefix      = "MCPProxy did not complete the session start: "
	msgNotRunningPrefix        = "MCPProxy is not running (waited "
	msgNotRunningSuffix        = "). Open the MCPProxy app or run 'mcpproxy serve'."
	msgNotRunningFixed         = "MCPProxy is not running. Open the MCPProxy app or run 'mcpproxy serve'."
	msgInitializedWithheldLine = msgSessionStartPrefix + "the notification contained the credential"
	msgLostLine                = "mcpproxy stdio: the connection to MCPProxy was lost; restart the MCP client to reconnect"
	msgTooLargeLine            = "mcpproxy stdio: a stdin message exceeded 32 MiB"
	msgStdinFailedLine         = "mcpproxy stdio: reading stdin failed"
	msgStdoutFailedLine        = "mcpproxy stdio: stdout failed"
	msgInitInvalidLine         = "mcpproxy stdio: the client's initialize was invalid"
	msgNotifDroppedLine        = "mcpproxy stdio: a notification was dropped: too many pending messages"
	msgNotifRejectedLine       = "mcpproxy stdio: a notification was not accepted by MCPProxy"
	msgStreamTooLargeLine      = "mcpproxy stdio: the server stream sent an event over 32 MiB; stream stopped"
	msgInitRefusedLine         = "mcpproxy stdio: MCPProxy refused initialize"
	msgCoreTooOldLine          = "mcpproxy stdio: the MCPProxy on the socket is too old for a scoped credential; upgrade it"
)

// contractMessages are the synthesised messages of the contract.
var contractMessages = []string{
	msgParseError, msgInvalidRequest, msgBatch, msgMethodNotFound,
	msgInitializeFirst, msgAlreadyInitialized, msgReservedID, msgCredentialInBody,
	msgWithheld, msgWithheldLine, msgUnsupportedVersion, msgScopedUnsupported,
	msgProgressTooLarge, msgTooManyServerReqs, msgTooManyPending, msgCancelledEarlier,
	msgUncertain, msgNotDelivered, msgRefusedPrefix, msgRefusalWithheld,
	msgSessionStartPrefix, msgNotRunningPrefix, msgNotRunningSuffix, msgNotRunningFixed,
	msgLostLine, msgTooLargeLine, msgStdinFailedLine, msgStdoutFailedLine, msgCoreTooOldLine, msgInitRefusedLine,
	msgInitInvalidLine, msgNotifDroppedLine, msgNotifRejectedLine, msgStreamTooLargeLine,
}

// FixedTexts returns every fixed text the bridge may print or send, for the
// FR-004 startup check (a credential occurring in one of them is refused).
func FixedTexts() []string {
	texts := append([]string(nil), contractMessages...)
	texts = append(texts,
		"jsonrpc", "2.0", "result", "error", "method", "params", "code", "message", "data",
		"Error: ", "Accept", "Content-Type", "application/json", "text/event-stream",
		"application/json, text/event-stream", // the Accept value as sent
		"Mcp-Session-Id", "MCP-Protocol-Version", "X-MCPProxy-Instance", "X-API-Key",
		"User-Agent", "Host", "Connection", "close", "Content-Length", "Transfer-Encoding",
		"chunked", "GET", "POST", "DELETE", "HTTP/1.1", "/ready", "localhost",
		refusalNoText, // the text of a refusal without a body
	)
	// Go writes header names in canonical form (MCP-Protocol-Version goes
	// out as Mcp-Protocol-Version): both spellings are fixed text.
	// A header goes out as "Name: value": the credential cannot hold the
	// space, so the name with its colon is the longest fixed part.
	for _, h := range []string{"Accept", "Content-Type", "Mcp-Session-Id", "MCP-Protocol-Version",
		"X-MCPProxy-Instance", "X-API-Key", "User-Agent", "Host", "Connection", "Content-Length", "Transfer-Encoding"} {
		texts = append(texts, http.CanonicalHeaderKey(h), h+":", http.CanonicalHeaderKey(h)+":")
	}
	// Every complete id:null error frame the bridge can synthesise.
	msgs := append([]string(nil), contractMessages...)
	msgs = append(msgs, fixedPart(msgNotRunningPrefix), fixedPart(msgRefusedPrefix), fixedPart(msgSessionStartPrefix))
	for _, code := range []int{codeParseError, codeInvalidRequest, codeMethodNotFound, codeInvalidParams, codeInternal} {
		for _, m := range msgs {
			texts = append(texts, string(errorFrame(nil, code, m, nil)))
		}
	}
	return texts
}

// errorFrame serialises a JSON-RPC error response. id is the raw id (nil →
// null). data, when non-nil, is marshalled into the error's data member.
func errorFrame(id []byte, code int, msg string, data any) []byte {
	if id == nil {
		id = []byte("null")
	}
	m, _ := json.Marshal(msg)
	var b strings.Builder
	b.WriteString(`{"jsonrpc":"2.0","id":`)
	b.Write(id)
	b.WriteString(`,"error":{"code":`)
	b.WriteString(strconv.Itoa(code))
	b.WriteString(`,"message":`)
	b.Write(m)
	if data != nil {
		if d, err := json.Marshal(data); err == nil {
			b.WriteString(`,"data":`)
			b.Write(d)
		}
	}
	b.WriteString("}}")
	return []byte(b.String())
}

// ExitError ends the bridge with a process exit code. Line is the single
// stderr line describing the cause (already credential-checked); it is empty
// for exit 0.
type ExitError struct {
	Code int
	Line string
	// afterEnd: recorded after stdin had already reached EOF, so it does
	// not decide the exit code (FR-015), only what held requests are told.
	afterEnd bool
}

func (e *ExitError) Error() string { return e.Line }

// EscapeControl replaces every control character (CR and LF included) with
// \uXXXX so a dynamic part cannot add lines or terminal controls (FR-005).
func EscapeControl(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == utf8.RuneError || displayControl(r) {
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// displayControl reports format characters that reorder or break a
// rendered line: bidi embeddings, overrides and isolates, marks, and the
// Unicode line and paragraph separators.
func displayControl(r rune) bool {
	switch {
	case r == 0x061c, r == 0x200e, r == 0x200f, r == 0x2028, r == 0x2029:
		return true
	case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
		return true
	}
	return false
}

const refusalNoText = "(no text)"

// refusalText prepares HTTP refusal text for an error message (FR-005,
// FR-013): withheld when it contains the credential or a backslash, control
// characters escaped, trimmed to 1 KiB.
func refusalText(body []byte, cred string) string {
	s := string(body)
	if strings.Contains(s, `\`) || (cred != "" && strings.Contains(s, cred)) {
		return msgRefusalWithheld
	}
	s = EscapeControl(strings.TrimSpace(s))
	if len(s) > 1024 {
		s = s[:1024]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	if s == "" {
		return refusalNoText
	}
	return s
}
