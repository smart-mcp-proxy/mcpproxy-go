package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// GetOAuthCommand is `mcpproxy oauth`: browser-login administration (Spec
// 145): remote sign-in requests, remote clients and the remote-mode reset.
// Every subcommand needs the running core and works only from this machine
// (socket or a local request): REST is never served to a remote request.
func GetOAuthCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "oauth",
		Short: "Browser login (OAuth) administration",
	}
	cmd.AddCommand(oauthRequestsCommand())
	remote := &cobra.Command{
		Use:   "remote",
		Short: "Remote mode: browser login through your own tunnel",
		Long: `Remote mode (remote_oauth in the config, off by default, personal edition)
lets ChatGPT and claude.ai sign in through a tunnel you run (for example
cloudflared pointed at http://localhost:8080) and call the tools of one profile
that has "Allow remote connection through the tunnel" (allow_remote) on.
Nothing else of MCPProxy answers through the tunnel. Each sign-in waits until
you type the code its browser shows: mcpproxy oauth requests approve --code.

After the tunnel is up, check from outside it that
<public_origin>/api/v1/status and <public_origin>/mcp answer 404 (for example
https://mcp.example.com/api/v1/status). Turn remote mode on before starting the
tunnel: until then requests are not classified.

Guide: https://docs.mcpproxy.app/features/remote-oauth

Examples:
  mcpproxy oauth remote status
  mcpproxy profile update chatgpt-ro --allow-remote on
  mcpproxy oauth remote clients add chatgpt --profile chatgpt-ro --name ChatGPT
  mcpproxy oauth requests approve --code K7QM-2XFD`,
	}
	remote.AddCommand(oauthRemoteStatusCommand(), oauthRemoteResetCommand(), oauthRemoteClientsCommand())
	cmd.AddCommand(remote)
	silenceUsageOnRun(cmd)
	return cmd
}

func oauthSession(group string) (*restSession, error) {
	return newRESTSession(group)
}

// oauthCall runs one REST call and prints its data with -o json|yaml; it
// returns the data for the table output.
func oauthCall(group, method, path string, body any) (json.RawMessage, error) {
	s, err := oauthSession(group)
	if err != nil {
		return nil, err
	}
	data, ref, err := s.call(method, path, body)
	if err := refusalError(ref, err); err != nil {
		return nil, err
	}
	return data, nil
}

func shortTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04")
}

// --- oauth requests ------------------------------------------------------------

func oauthRequestsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "requests",
		Short: "Remote sign-in requests waiting for approval",
		Long: `A remote sign-in waits for approval on this machine. The browser that asked
shows a code; approve the request by typing that code. The code is never shown
here, so approving proves you are looking at the same request.`,
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List pending remote sign-in requests",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			data, err := oauthCall("oauth requests list", http.MethodGet, "/api/v1/oauth/remote/requests", nil)
			if err != nil {
				return err
			}
			if structuredOutput() {
				return printData(data)
			}
			var v struct {
				Requests []runtime.RemoteRequestView `json:"requests"`
			}
			if err := json.Unmarshal(data, &v); err != nil {
				return err
			}
			if len(v.Requests) == 0 {
				fmt.Println("No pending remote sign-in requests.")
				return nil
			}
			rows := make([][]string, 0, len(v.Requests))
			for _, r := range v.Requests {
				state := "ready"
				if !r.Eligible {
					state = "blocked: " + r.BlockedBy
				}
				rows = append(rows, []string{r.RequestID, r.ClientID, remoteClientKind(r.Native), r.Profile, r.RedirectHost, r.RequesterAddr, shortTime(r.ExpiresAt), state})
			}
			return printTable([]string{"REQUEST", "CLIENT", "KIND", "PROFILE", "RETURNS TO", "FROM", "EXPIRES", "STATE"}, rows)
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "show <request-id>",
		Short: "Show one remote sign-in request",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			data, err := oauthCall("oauth requests show", http.MethodGet, "/api/v1/oauth/remote/requests/"+url.PathEscape(args[0]), nil)
			if err != nil {
				return err
			}
			if structuredOutput() {
				return printData(data)
			}
			var r runtime.RemoteRequestView
			if err := json.Unmarshal(data, &r); err != nil {
				return err
			}
			rows := [][]string{
				{"Request", r.RequestID}, {"Client", r.ClientID}, {"Name", r.DisplayName},
				{"Reports itself as", r.ReportedName}, {"Profile", r.Profile}, {"Profile max tier", r.ProfileMaxTier},
				{"Can sign in", strconv.FormatBool(r.Eligible)}, {"Blocked by", r.BlockedBy},
				{"Kind", remoteClientKind(r.Native)}, {"Returns to", r.RedirectHost}, {"From", r.RequesterAddr}, {"Existing logins", strconv.Itoa(r.ExistingLogins)},
				{"Created", shortTime(r.CreatedAt)}, {"Expires", shortTime(r.ExpiresAt)}, {"Status", r.Status},
			}
			return printTable([]string{"FIELD", "VALUE"}, rows)
		},
	})
	var code, requestID string
	approve := &cobra.Command{
		Use:   "approve --code <code>",
		Short: "Approve a remote sign-in request by the code its browser shows",
		Long: `Approve the pending remote sign-in request whose browser shows <code>.
With --request the code must belong to that request. Five wrong codes cancel
every pending remote request.

Examples:
  mcpproxy oauth requests approve --code K7QM-2XFD`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if code == "" {
				return flagValidationError{fmt.Errorf("--code is required: type the code the remote browser shows")}
			}
			data, err := oauthCall("oauth requests approve", http.MethodPost, "/api/v1/oauth/remote/requests/approve",
				map[string]string{"code": code, "request_id": requestID})
			if err != nil {
				return err
			}
			if structuredOutput() {
				return printData(data)
			}
			var r runtime.RemoteRequestView
			if err := json.Unmarshal(data, &r); err != nil {
				return err
			}
			fmt.Printf("Approved: %s signs in with profile %q. Its browser continues on its own.\n", r.ClientID, r.Profile)
			return nil
		},
	}
	approve.Flags().StringVar(&code, "code", "", "the code the remote browser shows")
	approve.Flags().StringVar(&requestID, "request", "", "the request the code must belong to")
	cmd.AddCommand(approve)
	cmd.AddCommand(&cobra.Command{
		Use:   "deny <request-id>",
		Short: "Deny a remote sign-in request",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			data, err := oauthCall("oauth requests deny", http.MethodPost, "/api/v1/oauth/remote/requests/"+url.PathEscape(args[0])+"/deny", nil)
			if err != nil {
				return err
			}
			if structuredOutput() {
				return printData(data)
			}
			fmt.Println("Denied.")
			return nil
		},
	})
	return cmd
}

// --- oauth remote status -------------------------------------------------------

func oauthRemoteStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show remote mode, its traffic and its warnings",
		Long: `Shows whether remote mode is on, its public address, the remote requests of
the last 24 hours, remote clients, sign-ins and pending requests, the profiles
open to remote clients, and the doctor warnings of remote mode (the same
section as mcpproxy doctor). Needs the running core.

Examples:
  mcpproxy oauth remote status
  mcpproxy oauth remote status -o json`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			data, err := oauthCall("oauth remote status", http.MethodGet, "/api/v1/oauth/remote/status", nil)
			if err != nil {
				return err
			}
			if structuredOutput() {
				return printData(data)
			}
			var rep contracts.RemoteOAuthReport
			if err := json.Unmarshal(data, &rep); err != nil {
				return err
			}
			for _, line := range remoteOAuthLines(rep) {
				fmt.Println(line)
			}
			return nil
		},
	}
}

// --- oauth remote reset --------------------------------------------------------

func oauthRemoteResetCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "reset",
		Short: "Forget that remote mode was ever used",
		Long: `Once remote mode has been switched on, tunnel traffic stays refused (404 on
every path) even after remote_oauth.enabled is switched off, so a tunnel left
running reaches nothing. Reset removes every remote client, registration and
login, then forgets that remote mode was used: requests are no longer
classified and the install behaves as before remote mode was first switched
on. Refused while remote mode is on. Needs the running core and works only
from this machine (socket or a local request).

Examples:
  mcpproxy oauth remote reset`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			data, err := oauthCall("oauth remote reset", http.MethodPost, "/api/v1/oauth/remote/reset", nil)
			if err != nil {
				return err
			}
			if structuredOutput() {
				return printData(data)
			}
			var v struct {
				LoginsRevoked int `json:"logins_revoked"`
			}
			_ = json.Unmarshal(data, &v)
			fmt.Printf("Remote mode reset: %d remote login(s) revoked; tunnel traffic is no longer refused while remote mode is off.\n", v.LoginsRevoked)
			return nil
		},
	}
}

// --- oauth remote clients ------------------------------------------------------

func printRemoteClient(data json.RawMessage) error {
	if structuredOutput() {
		return printData(data)
	}
	var c runtime.RemoteClientView
	if err := json.Unmarshal(data, &c); err != nil {
		return err
	}
	state := "can sign in"
	if !c.Usable {
		state = "blocked: " + c.BlockedBy
	}
	return printTable([]string{"FIELD", "VALUE"}, [][]string{
		{"Client", c.ClientID}, {"Name", c.DisplayName}, {"Kind", remoteClientKind(c.Native)}, {"Profile", c.Profile}, {"State", state},
		{"Logins", strconv.Itoa(c.Logins)}, {"Last used", shortTime(c.LastUsedAt)}, {"URL", remoteClientURL(c)},
	})
}

// remoteClientURL is the address to paste into the client, from the one place
// the core builds it (mcp_url). Without one (remote mode off or no public
// origin) it says so next to the path instead of printing a half-built URL.
func remoteClientURL(c runtime.RemoteClientView) string {
	if c.MCPURL != "" {
		return c.MCPURL
	}
	return "- (remote mode off or no public origin; path " + c.ResourcePath + ")"
}

// remoteClientKind names a remote client's kind for people.
func remoteClientKind(native bool) string {
	if native {
		return "desktop app (loopback return)"
	}
	return "web connector (https allow-list)"
}

func printRevoked(data json.RawMessage, what string) error {
	if structuredOutput() {
		return printData(data)
	}
	var v struct {
		LoginsRevoked int `json:"logins_revoked"`
	}
	_ = json.Unmarshal(data, &v)
	fmt.Printf("%s: %d login(s) revoked.\n", what, v.LoginsRevoked)
	return nil
}

func oauthRemoteClientsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "clients",
		Short: "Clients that may sign in through the tunnel",
		Long: `A remote client signs in at <public origin>/mcp/oauth/<client-id> (the URL
column of list, the URL row of show and add) and is bound
to one profile, which must allow remote connections:
  mcpproxy profile update <profile> --allow-remote on`,
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List remote clients",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			data, err := oauthCall("oauth remote clients list", http.MethodGet, "/api/v1/oauth/remote/clients", nil)
			if err != nil {
				return err
			}
			if structuredOutput() {
				return printData(data)
			}
			var v struct {
				Clients []runtime.RemoteClientView `json:"clients"`
			}
			if err := json.Unmarshal(data, &v); err != nil {
				return err
			}
			if len(v.Clients) == 0 {
				fmt.Println("No remote clients. Add one with: mcpproxy oauth remote clients add <client-id> --profile <profile>")
				return nil
			}
			rows := make([][]string, 0, len(v.Clients))
			for _, c := range v.Clients {
				state := "can sign in"
				if !c.Usable {
					state = "blocked: " + c.BlockedBy
				}
				rows = append(rows, []string{c.ClientID, remoteClientKind(c.Native), c.Profile, state, strconv.Itoa(c.Logins), shortTime(c.LastUsedAt), remoteClientURL(c)})
			}
			return printTable([]string{"CLIENT", "KIND", "PROFILE", "STATE", "LOGINS", "LAST USED", "URL"}, rows)
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "show <client-id>",
		Short: "Show one remote client",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			data, err := oauthCall("oauth remote clients show", http.MethodGet, "/api/v1/oauth/remote/clients/"+url.PathEscape(args[0]), nil)
			if err != nil {
				return err
			}
			return printRemoteClient(data)
		},
	})
	var addProfile, addName string
	var addNative bool
	add := &cobra.Command{
		Use:   "add <client-id> --profile <profile> [--native]",
		Short: "Add a remote client bound to a profile that allows remote connections",
		Long: `--native marks a desktop app (Codex, Claude Code, Cursor): its sign-in returns
to a loopback address (http://127.0.0.1:<port>/..., http://[::1]:<port>/... or
http://localhost:<port>/...) on the computer the app runs on, any port. Leave
it off for web connectors (ChatGPT, claude.ai), which return to an https
address on the redirect_uris allow-list.

Examples:
  mcpproxy profile update chatgpt-ro --allow-remote on
  mcpproxy oauth remote clients add chatgpt --profile chatgpt-ro --name ChatGPT
  mcpproxy oauth remote clients add codex --profile chatgpt-ro --name Codex --native`,
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if addProfile == "" {
				return flagValidationError{fmt.Errorf("--profile is required")}
			}
			body := map[string]any{"client_id": args[0], "display_name": addName, "profile": addProfile}
			if addNative {
				// Sent only when set, so a plain add still works against an
				// older core that does not know the field.
				body["native"] = true
			}
			data, err := oauthCall("oauth remote clients add", http.MethodPost, "/api/v1/oauth/remote/clients", body)
			if err != nil {
				return err
			}
			return printRemoteClient(data)
		},
	}
	add.Flags().StringVar(&addProfile, "profile", "", "profile the client is bound to (must allow remote connections)")
	add.Flags().StringVar(&addName, "name", "", "display name")
	add.Flags().BoolVar(&addNative, "native", false, "a desktop app whose sign-in returns to a loopback address on its own computer")
	cmd.AddCommand(add)
	cmd.AddCommand(&cobra.Command{
		Use:   "set-native <client-id> on|off",
		Short: "Mark a remote client as a desktop app (on) or a web connector (off)",
		Long: `on: the client's sign-in may return to a loopback address on the computer the
app runs on (any port). off: only the https redirect_uris allow-list; open
sign-in requests of the client end and a code not yet exchanged is refused.
Existing logins stay; end them with: mcpproxy oauth remote clients revoke <client-id>`,
		Args: cobra.ExactArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			var native bool
			switch args[1] {
			case "on":
				native = true
			case "off":
			default:
				return flagValidationError{fmt.Errorf("the second argument must be on or off")}
			}
			data, err := oauthCall("oauth remote clients set-native", http.MethodPut, "/api/v1/oauth/remote/clients/"+url.PathEscape(args[0])+"/native",
				map[string]bool{"native": native})
			if err != nil {
				return err
			}
			return printRemoteClient(data)
		},
	})
	var bindProfile string
	bind := &cobra.Command{
		Use:   "bind <client-id> --profile <profile>",
		Short: "Bind a remote client to another profile",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if bindProfile == "" {
				return flagValidationError{fmt.Errorf("--profile is required")}
			}
			data, err := oauthCall("oauth remote clients bind", http.MethodPut, "/api/v1/oauth/remote/clients/"+url.PathEscape(args[0])+"/binding",
				map[string]string{"profile": bindProfile})
			if err != nil {
				return err
			}
			return printRemoteClient(data)
		},
	}
	bind.Flags().StringVar(&bindProfile, "profile", "", "profile the client is bound to (must allow remote connections)")
	cmd.AddCommand(bind)
	cmd.AddCommand(&cobra.Command{
		Use:   "revoke <client-id>",
		Short: "Revoke every login of a remote client (the client stays)",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			data, err := oauthCall("oauth remote clients revoke", http.MethodPost, "/api/v1/oauth/remote/clients/"+url.PathEscape(args[0])+"/revoke", nil)
			if err != nil {
				return err
			}
			return printRevoked(data, "Revoked")
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "remove <client-id>",
		Short: "Revoke every login of a remote client and remove it",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			data, err := oauthCall("oauth remote clients remove", http.MethodDelete, "/api/v1/oauth/remote/clients/"+url.PathEscape(args[0]), nil)
			if err != nil {
				return err
			}
			return printRevoked(data, "Removed")
		},
	})
	return cmd
}
