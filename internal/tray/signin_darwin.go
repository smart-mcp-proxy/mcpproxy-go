//go:build !nogui && !headless && darwin

package tray

import "os/exec"

// signInButton is the confirm button the dialog script shows.
const signInButton = "Log in"

// The text goes in as arguments, never into the script, so a URL cannot
// change what runs. osascript exits non-zero on Cancel.
const signInDialogScript = `on run argv
display dialog (item 2 of argv) with title (item 1 of argv) buttons {"Cancel", "Log in"} default button "Log in" cancel button "Cancel" with icon caution
end run`

func showSignInDialog(title, message string) bool {
	return exec.Command("osascript", "-e", signInDialogScript, title, message).Run() == nil
}
