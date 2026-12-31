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

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
)

const (
	// maxCompletionValues is the protocol's ceiling for one answer.
	maxCompletionValues = 100
	// maxCompletionValueBytes is long enough for a file path. A longer value
	// is dropped, not cut: a cut suggestion is a wrong value.
	maxCompletionValueBytes = 4096
	// completionTimeout bounds one upstream request. A client asks while
	// the user types, so a slow answer is of no use.
	completionTimeout = 10 * time.Second
)

var (
	errCompletionFailed  = errors.New("the upstream server could not complete this argument")
	errCompletionBlocked = errors.New("argument suggestions blocked by sanitisation policy")
)

// completionOptions announces completion/complete and answers it for
// aggregated prompts and for aggregated resource templates (#1970), each only
// when its aggregation is on at construction: mcp-go fixes the capability
// then, so with both opt-ins off the handshake and the "not supported" answer
// are unchanged, and switching one on later needs a restart to offer its
// completion.
func (p *MCPProxyServer) completionOptions() []mcpserver.ServerOption {
	if p.config == nil {
		return nil
	}
	var opts []mcpserver.ServerOption
	if p.config.EnablePrompts && p.config.AggregateUpstreamPrompts {
		opts = append(opts, mcpserver.WithPromptCompletionProvider(promptCompleter{p}))
	}
	if p.config.AggregateUpstreamResources {
		opts = append(opts, mcpserver.WithResourceCompletionProvider(resourceTemplateCompleter{p}))
	}
	if len(opts) > 0 {
		opts = append(opts, mcpserver.WithCompletions())
	}
	return opts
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

	upstreamCtx, cancel := context.WithTimeout(ctx, completionTimeout)
	defer cancel()
	answer, err := p.upstreamManager.CompletePromptArgument(upstreamCtx, stamp.server, stamp.prompt, arg, cc)
	if err != nil {
		// The upstream's own text is not checked by the output policy, so it
		// stays in the log.
		p.logger.Debug("prompt argument completion failed",
			zap.String("server", stamp.server), zap.String("prompt", stamp.prompt), zap.String("error", scrubUpstreamText(err.Error())))
		return nil, errCompletionFailed
	}
	if answer == nil {
		return &mcp.Completion{}, nil
	}
	out, record, err := p.applyCompletionPolicy(ctx, stamp.server, stamp.prompt, "prompt", boundCompletion(answer))
	record()
	return out, err
}

// boundCompletion holds an upstream answer to the protocol's limits.
func boundCompletion(in *mcp.Completion) *mcp.Completion {
	out := &mcp.Completion{Total: in.Total, HasMore: in.HasMore}
	for _, v := range in.Values {
		if len(v) > maxCompletionValueBytes {
			out.Total = 0 // it counts a value the client never sees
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
// Only an intervention leaves an activity row, since clients ask on every
// keystroke; the returned func writes it. target is what the row names (the
// prompt or the scrubbed template), kind the word for it.
func (p *MCPProxyServer) applyCompletionPolicy(ctx context.Context, server, target, kind string, answer *mcp.Completion) (*mcp.Completion, func(), error) {
	none := func() {}
	pol := p.skillPolicy() // the live policy, with its own detector
	critical := pol.cfg.IsBlock() &&
		slices.ContainsFunc(answer.Values, func(v string) bool { return hasCriticalDetection(pol.detector, v) })
	d := pol.decide(critical)

	record := func(action, reason string) func() {
		return func() {
			requestID := reqcontext.GetRequestID(ctx)
			if requestID == "" {
				requestID = mintCorrelationID("completion_complete", server, target)
			}
			p.emitActivityPolicyDecision(ctx, server, target, sessionIDFromContext(ctx), requestID,
				action, reason, telemetry.BlockReasonOutputSanitisation)
		}
	}
	if d.block {
		return nil, record("blocked", "critical sensitive data detected in "+kind+" argument suggestions"), errCompletionBlocked
	}
	if !d.redact && !d.strip {
		return answer, none, nil
	}

	redacted, cats, classes := 0, map[string]struct{}{}, map[string]struct{}{}
	kept := make([]string, 0, len(answer.Values))
	for _, v := range answer.Values {
		clean, n := pol.sanitise(v, d, cats, classes)
		redacted += n
		if clean == v {
			kept = append(kept, v)
		}
	}
	if withheld := len(answer.Values) - len(kept); withheld > 0 {
		action, reason := summariseSanitisation(redacted, cats, classes)
		answer.Values, answer.Total = kept, 0
		return answer, record(action, fmt.Sprintf("withheld %d %s argument suggestion(s): %s", withheld, kind, reason)), nil
	}
	return answer, none, nil
}
