package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
)

const (
	// maxCompletionValues is the protocol's ceiling for one answer.
	maxCompletionValues = 100
	// maxCompletionValueBytes is long enough for a file path. A longer value
	// is dropped, not cut: a cut suggestion is a wrong value.
	maxCompletionValueBytes = 4096
	// promptCompletionTimeout bounds one upstream request. A client asks while
	// the user types, so a slow answer is of no use.
	promptCompletionTimeout = 10 * time.Second
)

var (
	errPromptCompletionFailed  = errors.New("the upstream server could not complete this argument")
	errPromptCompletionBlocked = errors.New("prompt argument suggestions blocked by sanitisation policy")
)

// promptCompletionOptions announces completion/complete and answers it for
// aggregated prompts (#1970). It is empty unless upstream prompts are
// aggregated at construction: mcp-go fixes the capability then, so with the
// opt-in off the handshake and the "not supported" answer are unchanged, and
// switching it on later needs a restart to offer completion.
func (p *MCPProxyServer) promptCompletionOptions() []mcpserver.ServerOption {
	if p.config == nil || !p.config.EnablePrompts || !p.config.AggregateUpstreamPrompts {
		return nil
	}
	return []mcpserver.ServerOption{
		mcpserver.WithCompletions(),
		mcpserver.WithPromptCompletionProvider(promptCompleter{p}),
	}
}

type promptCompleter struct{ p *MCPProxyServer }

// CompletePromptArgument answers for a prompt the caller could fetch. mcp-go
// runs no prompt filter for completion/complete, so the prompts/get checks are
// made here; an unknown, withheld or unreachable prompt gives one answer.
func (c promptCompleter) CompletePromptArgument(ctx context.Context, name string, arg mcp.CompleteArgument, cc mcp.CompleteContext) (*mcp.Completion, error) {
	p := c.p
	notFound := fmt.Errorf("prompt '%s' not found: %w", name, errPromptNotFound)

	srv := mcpserver.ServerFromContext(ctx)
	if srv == nil {
		return nil, notFound
	}
	registered, ok := srv.ListPrompts()[name]
	if !ok || len(p.filterAggregatedPromptsForAuth(ctx, []mcp.Prompt{registered.Prompt})) == 0 {
		return nil, notFound
	}
	if _, builtin := builtinPromptNames[name]; builtin {
		return &mcp.Completion{}, nil
	}
	stamp, _ := aggregatedPromptStampOf(registered.Prompt)
	cfg := p.currentConfig()
	if cfg == nil || !cfg.EnablePrompts || !cfg.AggregateUpstreamPrompts ||
		p.authorizeAggregatedPromptServer(ctx, stamp.server) != nil {
		return nil, notFound
	}
	if !slices.ContainsFunc(registered.Prompt.Arguments, func(a mcp.PromptArgument) bool { return a.Name == arg.Name }) {
		return &mcp.Completion{}, nil
	}

	upstreamCtx, cancel := context.WithTimeout(ctx, promptCompletionTimeout)
	defer cancel()
	answer, err := p.upstreamManager.CompletePromptArgument(upstreamCtx, stamp.server, stamp.prompt, arg, cc)
	if err != nil {
		// The upstream's own text is not checked by the output policy, so it
		// stays in the log.
		p.logger.Debug("prompt argument completion failed",
			zap.String("server", stamp.server), zap.String("prompt", stamp.prompt), zap.Error(err))
		return nil, errPromptCompletionFailed
	}
	if answer == nil {
		return &mcp.Completion{}, nil
	}
	return p.applyCompletionPolicy(ctx, stamp.server, stamp.prompt, boundCompletion(answer))
}

// boundCompletion holds an upstream answer to the protocol's limits.
func boundCompletion(in *mcp.Completion) *mcp.Completion {
	out := &mcp.Completion{Total: in.Total, HasMore: in.HasMore}
	for _, v := range in.Values {
		if len(v) > maxCompletionValueBytes {
			continue
		}
		if len(out.Values) == maxCompletionValues {
			out.HasMore = true
			break
		}
		out.Values = append(out.Values, v)
	}
	if out.Total < len(out.Values) {
		out.Total = 0 // omitted: the upstream's count is not usable
	}
	return out
}

// applyCompletionPolicy runs the output policy over the suggestions. A client
// inserts a suggestion as typed, so one the policy would rewrite is withheld
// rather than changed, and none is wrapped in the untrusted-content frame.
// Only an intervention leaves an activity row: clients ask on every keystroke.
func (p *MCPProxyServer) applyCompletionPolicy(ctx context.Context, server, prompt string, answer *mcp.Completion) (*mcp.Completion, error) {
	cfg := p.config.OutputSanitisation
	if cfg == nil {
		cfg = config.DefaultOutputSanitisationConfig()
	}
	critical := cfg.IsBlock() && p.sanitisationDetector != nil &&
		slices.ContainsFunc(answer.Values, func(v string) bool { return hasCriticalDetection(p.sanitisationDetector, v) })
	d := evaluateOutputSanitisation(cfg, contracts.ContentTrustUntrusted, critical)

	record := func(action, reason string) {
		requestID := reqcontext.GetRequestID(ctx)
		if requestID == "" {
			requestID = mintCorrelationID("completion_complete", server, prompt)
		}
		p.emitActivityPolicyDecision(ctx, server, prompt, sessionIDFromContext(ctx), requestID,
			action, reason, telemetry.BlockReasonOutputSanitisation)
	}
	if d.block {
		record("blocked", "critical sensitive data detected in prompt argument suggestions")
		return nil, errPromptCompletionBlocked
	}
	if !d.redact && !d.strip {
		return answer, nil
	}

	redacted, cats, classes := 0, map[string]struct{}{}, map[string]struct{}{}
	kept := make([]string, 0, len(answer.Values))
	for _, v := range answer.Values {
		clean, n := p.sanitiseTextValue(v, d, cfg.EnabledStripClasses(), cats, classes)
		redacted += n
		if clean == v {
			kept = append(kept, v)
		}
	}
	if withheld := len(answer.Values) - len(kept); withheld > 0 {
		action, reason := summariseSanitisation(redacted, cats, classes)
		record(action, fmt.Sprintf("withheld %d prompt argument suggestion(s): %s", withheld, reason))
		answer.Values, answer.Total = kept, 0
	}
	return answer, nil
}
