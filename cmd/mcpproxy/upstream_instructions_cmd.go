package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

// Spec 146: `mcpproxy upstream instructions <server> [--diff]` and
// `upstream instructions approve|block|unblock <server>`. Approval is bound to
// what was printed: the command reads the record, prints the current text and
// sends exactly its hash and the server incarnation.

func newUpstreamInstructionsCmd() *cobra.Command {
	var diff bool
	cmd := &cobra.Command{
		Use:   "instructions <server>",
		Short: "Show the reviewed upstream instructions of a server",
		Long: `Show the instructions a server sent in its initialize handshake and their review
state. Agents on /mcp/s/<server> receive only the approved copy. With --diff the
approved copy is compared with the current text.

Statuses: none, checking, pending, approved, changed, unusable, absent, blocked, off.

Examples:
  mcpproxy upstream instructions weather
  mcpproxy upstream instructions weather --diff
  mcpproxy upstream instructions approve weather
  mcpproxy upstream instructions block weather`,
		Args: argsOrHelpJSON(cobra.ExactArgs(1)),
		RunE: func(c *cobra.Command, args []string) error {
			c.SilenceUsage = true
			return termSafeErr(runInstructionsShow(args[0], diff))
		},
	}
	cmd.Flags().BoolVar(&diff, "diff", false, "Compare the approved copy with the current text")
	cmd.AddCommand(newInstructionsApproveCmd(), newInstructionsBlockCmd(true), newInstructionsBlockCmd(false))
	return cmd
}

func fetchInstructions(ctx context.Context, server string) (*cliclient.Client, *contracts.InstructionsResponse, error) {
	s, err := newRESTSession("upstream")
	if err != nil {
		return nil, nil, err
	}
	v, err := s.client.GetServerInstructions(ctx, server)
	if err != nil {
		return nil, nil, err
	}
	return s.client, v, nil
}

func runInstructionsShow(server string, diff bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), skillsCallTimeout)
	defer cancel()
	_, v, err := fetchInstructions(ctx, server)
	if err != nil {
		return err
	}
	if diff {
		return printInstructionsDiff(v)
	}
	if structuredOutput() {
		return printJSONValue(v)
	}
	fmt.Printf("Server:     %s (incarnation %d)\n", termSafe(v.Server), v.Incarnation)
	fmt.Printf("Status:     %s\n", v.Status)
	fmt.Printf("Served:     %v\n", v.Served)
	if v.OperatorReviewRequired {
		fmt.Println("Review:     operator review required (the server was quarantined)")
	}
	if v.UnusableReason != nil {
		fmt.Printf("Unusable:   %s\n", termSafe(*v.UnusableReason))
	}
	if v.Approved != nil {
		fmt.Printf("Approved:   %s by %s\n", termSafe(v.Approved.Hash), termSafe(dash(v.Approved.ApprovedBy)))
	}
	if v.Current != nil {
		fmt.Printf("Current:    %s (%d bytes)\n", termSafe(v.Current.Hash), v.Current.Bytes)
	}
	if v.Scan != nil {
		fmt.Printf("Scan:       %s, complete=%v", termSafe(dash(v.Scan.Verdict)), v.Scan.Complete)
		if v.Scan.HoldReason != "" {
			fmt.Printf(", %s", termSafe(v.Scan.HoldReason))
		}
		fmt.Println()
		for _, f := range v.Scan.Findings {
			fmt.Printf("  - %s (%s)\n", termSafe(f.Rule), termSafe(f.Severity))
		}
	}
	if v.Current != nil && v.Current.Text != "" && (v.Approved == nil || v.Approved.Hash != v.Current.Hash) {
		fmt.Printf("\nCurrent text (not yet approved):\n%s\n", termSafeText(v.Current.Text))
	}
	if v.Approved != nil {
		fmt.Printf("\nApproved text:\n%s\n", termSafeText(v.Approved.Text))
	}
	return nil
}

type instructionsDiffDoc struct {
	Server       string `json:"server"`
	ApprovedHash string `json:"approved_hash"`
	CurrentHash  string `json:"current_hash"`
	Diff         string `json:"diff"`
	// Note says why Diff is empty although the texts differ.
	Note string `json:"note,omitempty"`
}

func printInstructionsDiff(v *contracts.InstructionsResponse) error {
	doc := instructionsDiffDoc{Server: v.Server}
	oldText, newText := "", ""
	if v.Approved != nil {
		doc.ApprovedHash, oldText = v.Approved.Hash, v.Approved.Text
	}
	if v.Current != nil {
		doc.CurrentHash, newText = v.Current.Hash, v.Current.Text
	}
	switch {
	case v.Current != nil && v.Current.Text == "" && v.Current.Bytes > 0:
		// An unusable text is not stored: without it there is nothing to
		// compare, and an empty one would read as a deletion.
		reason := ""
		if v.UnusableReason != nil {
			reason = fmt.Sprintf(" (%s)", *v.UnusableReason)
		}
		doc.Note = fmt.Sprintf("The current text of %d bytes cannot be used%s and is not stored, so it cannot be compared with the approved text.", v.Current.Bytes, reason)
	case doc.ApprovedHash != doc.CurrentHash:
		doc.Diff = unifiedDiff("approved", "current", oldText, newText)
	}
	if structuredOutput() {
		return printJSONValue(doc)
	}
	if doc.Note != "" {
		fmt.Println(termSafe(doc.Note))
		return nil
	}
	if doc.Diff == "" {
		fmt.Println("The current text is the approved text; nothing changed.")
		return nil
	}
	fmt.Print(termSafeText(doc.Diff))
	return nil
}

func newInstructionsApproveCmd() *cobra.Command {
	var yes bool
	var expectHash string
	cmd := &cobra.Command{
		Use:   "approve <server>",
		Short: "Approve a server's current instructions for exactly the text shown",
		Long: `Approve the instructions text the server sends now. The command prints the text
and its hash, asks for confirmation (or takes --yes), and sends the approval
bound to that hash and server incarnation. If the text changed in between, or
the server was replaced, nothing is approved and the command exits with status 1.
--expect-hash binds to a hash you read earlier.`,
		Args: argsOrHelpJSON(cobra.ExactArgs(1)),
		RunE: func(c *cobra.Command, args []string) error {
			c.SilenceUsage = true
			return termSafeErr(runInstructionsApprove(args[0], expectHash, yes))
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "Do not ask for confirmation")
	cmd.Flags().StringVar(&expectHash, "expect-hash", "", "Refuse unless the current instructions hash is this")
	return cmd
}

func runInstructionsApprove(server, expectHash string, yes bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*skillsCallTimeout)
	defer cancel()
	client, v, err := fetchInstructions(ctx, server)
	if err != nil {
		return err
	}
	if v.Current == nil || v.Current.Text == "" {
		return cliRefusalError{fmt.Errorf("server %s has no approvable instructions (status %s); nothing was approved", termSafe(server), v.Status)}
	}
	if expectHash != "" && v.Current.Hash != expectHash {
		return cliRefusalError{fmt.Errorf("the instructions of %s have hash %s, not the expected %s; review them again; nothing was approved", termSafe(server), v.Current.Hash, expectHash)}
	}
	review := os.Stdout
	if structuredOutput() {
		review = os.Stderr
	}
	shown := fmt.Sprintf("About to approve the instructions of %s (hash %s, server incarnation %d):\n%s\n",
		termSafe(server), v.Current.Hash, v.Incarnation, termSafeText(v.Current.Text))
	if _, werr := io.WriteString(review, shown); werr != nil {
		return cliRefusalError{fmt.Errorf("the review could not be written (%v); nothing was approved", werr)}
	}
	ok, err := confirmYes("Approve these instructions?", yes)
	if err != nil {
		return err
	}
	if !ok {
		fmt.Fprintln(review, "Nothing was approved.")
		return nil
	}
	// A fresh deadline: the operator's reading time is not the request's.
	postCtx, postCancel := context.WithTimeout(context.Background(), skillsCallTimeout)
	defer postCancel()
	resp, err := client.ApproveServerInstructions(postCtx, server, contracts.InstructionsApproveRequest{ExpectedHash: v.Current.Hash, ExpectedIncarnation: v.Incarnation})
	if err != nil {
		var stale *cliclient.SkillsStaleReviewError
		if errors.As(err, &stale) {
			return cliRefusalError{fmt.Errorf("the instructions of %s changed after they were shown; nothing was approved. Run the command again", termSafe(server))}
		}
		return err
	}
	if structuredOutput() {
		return printJSONValue(resp)
	}
	if resp.Changed {
		fmt.Printf("Approved the instructions of %s.\n", termSafe(server))
	} else {
		fmt.Printf("The instructions of %s were already approved.\n", termSafe(server))
	}
	return nil
}

func newInstructionsBlockCmd(block bool) *cobra.Command {
	use, short := "unblock", "Clear the blocked mark of a server's instructions"
	if block {
		use, short = "block", "Block a server's instructions so agents never receive them"
	}
	return &cobra.Command{
		Use:   use + " <server>",
		Short: short,
		Args:  argsOrHelpJSON(cobra.ExactArgs(1)),
		RunE: func(c *cobra.Command, args []string) error {
			c.SilenceUsage = true
			return termSafeErr(runInstructionsBlock(args[0], block))
		},
	}
}

func runInstructionsBlock(server string, block bool) error {
	s, err := newRESTSession("upstream")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), skillsCallTimeout)
	defer cancel()
	resp, err := s.client.SetServerInstructionsBlocked(ctx, server, block, contracts.InstructionsBlockRequest{})
	if err != nil {
		return err
	}
	if structuredOutput() {
		return printJSONValue(resp)
	}
	verb := resp.Status
	if !resp.Changed {
		fmt.Printf("The instructions of %s were already %s.\n", termSafe(server), verb)
		return nil
	}
	fmt.Printf("The instructions of %s are %s.\n", termSafe(server), verb)
	return nil
}

// reviewInstructionsBinding fetches the server's instructions for
// `review approve --approve-instructions`, prints the text that will be
// approved and returns its hash. ok is false when there is nothing to
// approve (no text, or the review is switched off); that is printed too.
func reviewInstructionsBinding(server string) (hash string, incarnation int64, ok bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), skillsCallTimeout)
	defer cancel()
	_, v, err := fetchInstructions(ctx, server)
	if err != nil {
		return "", 0, false, err
	}
	out := os.Stdout
	if structuredOutput() {
		out = os.Stderr
	}
	if v.Status == "off" {
		fmt.Fprintf(out, "Instructions review is off for %s; --approve-instructions has nothing to approve.\n", termSafe(server))
		return "", 0, false, nil
	}
	if v.Current == nil || v.Current.Text == "" {
		fmt.Fprintf(out, "Server %s has no approvable instructions (status %s).\n", termSafe(server), v.Status)
		return "", 0, false, nil
	}
	if _, werr := fmt.Fprintf(out, "Instructions to approve (hash %s):\n%s\n", v.Current.Hash, termSafeText(v.Current.Text)); werr != nil {
		return "", 0, false, cliRefusalError{fmt.Errorf("the review could not be written (%v); nothing was approved", werr)}
	}
	return v.Current.Hash, v.Incarnation, true, nil
}

// approveReviewedInstructions approves hash on a trusted server after its
// tool review (`review approve --approve-instructions`) and prints the result.
func approveReviewedInstructions(server, hash string, incarnation int64) error {
	resp, err := postReviewedInstructions(server, hash, incarnation)
	if err != nil {
		return err
	}
	if resp.Changed {
		fmt.Printf("Approved the instructions of %s.\n", termSafe(server))
	} else {
		fmt.Printf("The instructions of %s were already approved.\n", termSafe(server))
	}
	return nil
}

// postReviewedInstructions sends the approval of hash, bound to the
// incarnation the review read (0 = the current one).
func postReviewedInstructions(server, hash string, incarnation int64) (*contracts.InstructionsDecisionResponse, error) {
	s, err := newRESTSession("upstream")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), skillsCallTimeout)
	defer cancel()
	resp, err := s.client.ApproveServerInstructions(ctx, server, contracts.InstructionsApproveRequest{ExpectedHash: hash, ExpectedIncarnation: incarnation})
	if err != nil {
		var stale *cliclient.SkillsStaleReviewError
		if errors.As(err, &stale) {
			return nil, cliRefusalError{fmt.Errorf("the instructions of %s changed after they were shown; they were not approved", termSafe(server))}
		}
		return nil, err
	}
	return resp, nil
}

// instructionsOutcome is the "instructions" object of the document that
// `review approve --approve-instructions -o json|yaml` prints for a trusted
// server.
type instructionsOutcome struct {
	// Status is approved, not_approved (refused), nothing_to_approve, or
	// unknown (the request failed; the core may have applied it).
	Status  string `json:"status"`
	Changed bool   `json:"changed"`
	Error   string `json:"error,omitempty"`
}

func instructionsOutcomeOf(decision *contracts.InstructionsDecisionResponse, err error) instructionsOutcome {
	var refusal cliRefusalError
	var apiErr *cliclient.APIError
	switch {
	case errors.As(err, &refusal),
		errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500:
		return instructionsOutcome{Status: "not_approved", Error: err.Error()}
	case err != nil:
		return instructionsOutcome{Status: "unknown", Error: err.Error()}
	}
	return instructionsOutcome{Status: decision.Status, Changed: decision.Changed}
}

// withInstructionsOutcome adds outcome to the data of a tools/approve answer,
// which is the document printed.
func withInstructionsOutcome(response []byte, outcome instructionsOutcome) ([]byte, error) {
	var envelope map[string]interface{}
	dec := json.NewDecoder(bytes.NewReader(response))
	dec.UseNumber()
	if err := dec.Decode(&envelope); err != nil {
		return nil, fmt.Errorf("the core's answer could not be read: %w", err)
	}
	data, ok := envelope["data"].(map[string]interface{})
	if !ok {
		return nil, errors.New("the core's answer has no data")
	}
	data["instructions"] = outcome
	return json.Marshal(envelope)
}
