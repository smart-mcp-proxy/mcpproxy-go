package main

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"
)

// GetOAuthCommand is `mcpproxy oauth`: browser-login administration. Spec 145
// PR-1 adds `oauth remote reset`; the sign-in request commands follow in a
// later slice.
func GetOAuthCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "oauth",
		Short: "Browser login (OAuth) administration",
	}
	remote := &cobra.Command{
		Use:   "remote",
		Short: "Remote mode: browser login through your own tunnel",
	}
	remote.AddCommand(&cobra.Command{
		Use:   "reset",
		Short: "Forget that remote mode was ever used",
		Long: `Once remote mode has been switched on, tunnel traffic stays refused (404 on
every path) even after remote_oauth.enabled is switched off, so a tunnel left
running reaches nothing. Reset forgets that remote mode was used: requests are
no longer classified and the install behaves as before remote mode was first
switched on. Refused while remote mode is on. Needs the running core and
works only from this machine (socket or a local request).

Examples:
  mcpproxy oauth remote reset`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			s, err := newRESTSession("oauth remote reset")
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := s.client.ResetRemoteOAuth(ctx); err != nil {
				return err
			}
			if structuredOutput() {
				return printJSONValue(map[string]bool{"reset": true})
			}
			fmt.Println("Remote mode reset: tunnel traffic is no longer refused while remote mode is off.")
			return nil
		},
	})
	cmd.AddCommand(remote)
	silenceUsageOnRun(cmd)
	return cmd
}
