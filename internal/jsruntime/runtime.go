package jsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2"
	"github.com/dop251/goja"
	"github.com/google/uuid"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// ExecutionOptions contains optional parameters for JavaScript execution
type ExecutionOptions struct {
	Input          map[string]interface{} // Input data accessible as global `input` variable
	TimeoutMs      int                    // Execution timeout in milliseconds
	MaxToolCalls   int                    // Maximum number of call_tool() invocations (0 = unlimited)
	AllowedServers []string               // Whitelist of allowed server names (empty = all allowed, unless RestrictToAllowed)
	ExecutionID    string                 // Unique execution ID for logging (auto-generated if empty)
	Language       string                 // Source language: "javascript" (default) or "typescript"
	MaxParallel    int                    // Default concurrency for call_tools() batches (0 = built-in default; per-batch options override this)
	MaxMemoryBytes int64                  // Heap growth budget for the execution (0 = DefaultMaxMemoryBytes, <0 = no budget)

	// RestrictToAllowed enforces AllowedServers even when it is empty. Set by the
	// Spec 057 profile path: an active profile with an empty effective server set
	// (deny-all profile, or a non-overlapping token∩profile) must deny ALL
	// call_tool() invocations rather than fall back to the "empty = allow all"
	// default. Leave false for unrestricted code_execution and agent-token scopes.
	RestrictToAllowed bool

	// Auth enforcement (Spec 031)
	AuthContext        *AuthInfo            // Auth context for permission enforcement (nil = no restrictions)
	ToolAnnotationFunc ToolAnnotationLookup // Function to look up tool annotations for permission checking

	// ToolGateFunc is the gate-capturing form of ToolAnnotationFunc (Spec
	// 105 FR-009; codex r9 I1): it answers the same tier AND hands back the
	// opaque per-call gate the host resolved it from, which the dispatch
	// that follows consumes through GatedToolCaller instead of taking a
	// second, independent read. When set it takes precedence over
	// ToolAnnotationFunc; leave nil to keep the tier-only contract.
	ToolGateFunc ToolGateLookup

	// AuthzObserver, when set, receives one AuthzGateReport per scope or
	// permission REFUSAL resolveDispatchGates decides — the lone call_tool()
	// and every call_tools() batch element alike — so the host can write the
	// Spec 107 `authz deny` audit line for a nested call that never reaches
	// the ToolCaller (the completion emitters never see it). A refused call
	// is reported exactly once; an allowed call is not reported here at all
	// (its `authz allow` is the host's, written at dispatch). nil = no-op.
	AuthzObserver AuthzObserver
	// ParentID is the wrapper's correlation id, echoed on every report so the
	// nested line carries parent_id (contracts/audit-line-events.md).
	ParentID string
}

// AuthzGateReport is one pre-dispatch refusal decided inside the sandbox
// (Spec 107 T102/T104). Arguments is the caller's args map with every
// `_auth_`-prefixed key removed (FR-015) — the observer hashes it, never
// records it.
type AuthzGateReport struct {
	Ctx             context.Context
	ParentID        string
	ServerName      string
	ToolName        string
	CanonicalTarget string // "server:tool"
	Denied          bool
	Code            ErrorCode // the envelope code of the refusal (SERVER_NOT_ALLOWED, ACCESS_DENIED, PERMISSION_DENIED)
	Message         string    // the envelope message shown to the script caller
	RequiredPerm    string    // the tier the lookup resolved, when one was resolved
	Arguments       map[string]interface{}
	BlockReason     string // host-defined typed cause of a profile policy refusal (Spec 108 FR-029); empty for every other refusal
}

// AuthzObserver receives AuthzGateReports. Implementations must be safe for
// concurrent use: call_tools() batch elements are gated on the script
// goroutine, but the observer contract does not promise that forever.
type AuthzObserver interface {
	ObserveAuthzGate(report AuthzGateReport)
}

// AuthInfo carries authentication context for permission enforcement in JS execution.
// This is a simplified view of the auth.AuthContext to avoid circular imports.
type AuthInfo struct {
	Type           string   // "admin", "agent", "user", etc.
	AgentName      string   // Name of the agent token
	AllowedServers []string // Servers this token can access (nil = all)
	Permissions    []string // Permission tiers: "read", "write", "destructive"
}

// isAdmin reports whether this identity is one of the two administrator
// AuthInfo.Type values — the same short-circuit CanAccessServer and
// HasPermission apply internally, promoted to its own predicate (Spec 105
// FR-010 gap G7) so a caller outside those two methods can ask the same
// question without re-deriving it. A nil receiver is NOT an administrator
// here (unlike the two methods above, whose nil-tolerant "everything is
// allowed" default exists for the STDIO/in-process caller that carries no
// AuthInfo at all — a different case from "this AuthInfo IS one").
func (a *AuthInfo) isAdmin() bool {
	return a != nil && (a.Type == "admin" || a.Type == "admin_user")
}

// CanAccessServer checks whether this auth context can access the named server.
func (a *AuthInfo) CanAccessServer(name string) bool {
	if a == nil || a.Type == "admin" || a.Type == "admin_user" {
		return true
	}
	if name == "" {
		return false
	}
	for _, s := range a.AllowedServers {
		if s == "*" || s == name {
			return true
		}
	}
	return false
}

// HasPermission checks whether this auth context includes the given permission.
func (a *AuthInfo) HasPermission(perm string) bool {
	if a == nil || a.Type == "admin" || a.Type == "admin_user" {
		return true
	}
	for _, p := range a.Permissions {
		if p == perm {
			return true
		}
	}
	return false
}

// ToolAnnotationLookup is a function that returns the permission tier required for a tool.
// Returns one of "read", "write", "destructive" — or PermissionTierUnresolved
// when the tool's identity cannot be resolved on a server the proxy knows, in
// which case the call is refused rather than authorized against any tier.
type ToolAnnotationLookup func(serverName, toolName string) string

// PermissionTierUnresolved is the ToolAnnotationLookup outcome for a name the
// populated discovery snapshot of a KNOWN, CONNECTED server does not contain
// (Spec 105 FR-009, research D4). It is not a tier: no permission set — not
// even an administrator's, which passes every tier check — may dispatch a
// tool the proxy cannot identify, so checkDispatchGates refuses the call with
// PERMISSION_DENIED and the upstream is never asked. A lookup that has no
// opinion (server unknown, no runtime, or a snapshot emptied by the server's
// own state — quarantined, disabled, disconnected) keeps answering with a
// tier so the server-level verdicts downstream answer as they always did.
const PermissionTierUnresolved = "unresolved"

// ToolGate is the opaque per-call capture a ToolGateLookup hands back beside
// the tier: whatever the host read to authorize the call, so the dispatch
// that follows runs on THAT read rather than on a second one that may
// disagree with it (Spec 105 FR-009; codex r9 I1). jsruntime never inspects
// it — it only carries it, unchanged, from the lookup to the dispatch of the
// same call. A nil gate means the lookup captured nothing and the dispatch
// falls back to ToolCaller.CallTool.
type ToolGate interface{}

// ToolGateLookup is ToolAnnotationLookup with the gate it decided the tier
// from: the tier follows the ToolAnnotationLookup contract exactly
// (including PermissionTierUnresolved), and the gate is handed to
// GatedToolCaller.CallToolWithGate if the call is authorized.
//
// args are the arguments the call will dispatch with, exactly (the same map
// the dispatch receives): a host decides argument rules on them (Spec 149
// FR-014). A gate that implements ReleaseGate() is released when the sandbox
// refuses the call after the lookup, so it never dispatches.
type ToolGateLookup func(serverName, toolName string, args map[string]interface{}) (tier string, gate ToolGate)

// releaseGate gives back what a captured gate holds for a call the sandbox
// refused after the lookup (Spec 149 limit units, slice 6b).
func releaseGate(gate ToolGate) {
	if r, ok := gate.(interface{ ReleaseGate() }); ok {
		r.ReleaseGate()
	}
}

// ToolCaller is an interface for calling upstream MCP tools
type ToolCaller interface {
	CallTool(ctx context.Context, serverName, toolName string, args map[string]interface{}) (interface{}, error)
}

// GatedToolCaller is the optional extension of ToolCaller a host implements
// to dispatch on the gate its ToolGateLookup captured for the same call. The
// sandbox uses it only when both are wired and the lookup returned a non-nil
// gate; every other combination dispatches through CallTool, unchanged.
type GatedToolCaller interface {
	ToolCaller
	CallToolWithGate(ctx context.Context, serverName, toolName string, args map[string]interface{}, gate ToolGate) (interface{}, error)
}

// dispatchTool performs one upstream call on the gate captured for it when
// the caller can consume one, and through the plain ToolCaller otherwise.
func dispatchTool(ctx context.Context, caller ToolCaller, serverName, toolName string, args map[string]interface{}, gate ToolGate) (interface{}, error) {
	if gate != nil {
		if gated, ok := caller.(GatedToolCaller); ok {
			return gated.CallToolWithGate(ctx, serverName, toolName, args, gate)
		}
	}
	return caller.CallTool(ctx, serverName, toolName, args)
}

// ExecutionContext tracks the state of a single JavaScript execution
type ExecutionContext struct {
	ExecutionID       string
	StartTime         time.Time
	EndTime           *time.Time
	Status            string // "running", "success", "error", "timeout"
	ToolCalls         []ToolCallRecord
	ResultValue       interface{}
	ErrorDetails      *JsError
	toolCaller        ToolCaller
	maxToolCalls      int
	maxParallel       int // configured default concurrency for call_tools() batches
	allowedServerMap  map[string]bool
	restrictToAllowed bool // enforce allowedServerMap even when empty (Spec 057 deny-all profile)

	// ctx is the execution's timeout context, wired by Execute. Every upstream
	// dispatch — the lone call_tool() and call_tools() batch workers alike —
	// runs under it so an in-flight call is cancelled with the execution
	// instead of outliving it.
	ctx context.Context

	// scriptDone is closed when the script goroutine returns. Execute may
	// return before that (on timeout it interrupts the VM and comes back to
	// the caller at once); anything that must observe the goroutine's end —
	// tests, mostly — waits on this instead of racing it.
	scriptDone chan struct{}

	// Auth enforcement (Spec 031)
	authInfo           *AuthInfo
	toolAnnotationFunc ToolAnnotationLookup
	toolGateFunc       ToolGateLookup // gate-capturing lookup; takes precedence over toolAnnotationFunc

	// guard bounds native recursion in the VM (stack_guard.go); values cross
	// between the VM and Go through its export and toJS.
	guard              *nativeGuard
	maxPermissionLevel string // Tracks highest permission used: read < write < destructive

	// Spec 107 T104: the host's authorization-decision observer and the
	// parent_id it installed (see ExecutionOptions.AuthzObserver).
	authzObserver AuthzObserver
	parentID      string
}

// ToolCallRecord represents a single call_tool() invocation
type ToolCallRecord struct {
	ServerName  string                 `json:"server_name"`
	ToolName    string                 `json:"tool_name"`
	Arguments   map[string]interface{} `json:"arguments"`
	StartTime   time.Time              `json:"start_time"`
	DurationMs  int64                  `json:"duration_ms"`
	Success     bool                   `json:"success"`
	Result      interface{}            `json:"result,omitempty"`
	ErrorDetail interface{}            `json:"error_details,omitempty"`
}

// newExecutionContext builds the per-execution state Execute drives and the
// host functions enforce against.
func newExecutionContext(caller ToolCaller, opts ExecutionOptions) *ExecutionContext {
	execCtx := &ExecutionContext{
		ExecutionID:        opts.ExecutionID,
		StartTime:          time.Now(),
		Status:             "running",
		ToolCalls:          make([]ToolCallRecord, 0),
		toolCaller:         caller,
		maxToolCalls:       opts.MaxToolCalls,
		maxParallel:        opts.MaxParallel,
		allowedServerMap:   make(map[string]bool),
		restrictToAllowed:  opts.RestrictToAllowed,
		authInfo:           opts.AuthContext,
		toolAnnotationFunc: opts.ToolAnnotationFunc,
		toolGateFunc:       opts.ToolGateFunc,
		maxPermissionLevel: "",
		authzObserver:      opts.AuthzObserver,
		parentID:           opts.ParentID,
	}

	// Build allowed server map for fast lookup
	for _, serverName := range opts.AllowedServers {
		execCtx.allowedServerMap[serverName] = true
	}

	return execCtx
}

// Execute runs JavaScript or TypeScript code in a sandboxed environment with tool call capabilities.
// When opts.Language is "typescript", the code is transpiled to JavaScript before execution.
func Execute(ctx context.Context, caller ToolCaller, code string, opts ExecutionOptions) *Result {
	result, _ := execute(ctx, caller, code, opts)
	return result
}

// execute is Execute plus the execution context it ran, which tests inspect for
// state the Result does not carry (recorded tool calls, the worker context).
//
// On timeout Execute interrupts the VM and returns without waiting for the
// script goroutine to unwind, so that goroutine may still append to the
// returned context's ToolCalls for a moment. A test that reads the context
// after a timeout MUST first wait on scriptDone (or synchronize via stub-side
// signalling, as the cancellation tests do) or it races.
func execute(ctx context.Context, caller ToolCaller, code string, opts ExecutionOptions) (*Result, *ExecutionContext) {
	// Generate execution ID if not provided
	if opts.ExecutionID == "" {
		opts.ExecutionID = uuid.New().String()
	}

	// Create execution context
	execCtx := newExecutionContext(caller, opts)

	// Validate language parameter
	if langErr := ValidateLanguage(opts.Language); langErr != nil {
		return NewErrorResult(langErr), execCtx
	}

	// Refuse source the parser could not take without overflowing the Go
	// stack (source_guard.go). TypeScript is checked, by a stricter count, in
	// TranspileTypeScript before esbuild parses it.
	if opts.Language != "typescript" {
		if err := checkSourceSize(code); err != nil {
			return sourceTooLargeResult(err), execCtx
		}
	}

	// Transpile TypeScript to JavaScript if needed
	if opts.Language == "typescript" {
		transpiled, transpileErr := TranspileTypeScript(code)
		if transpileErr != nil {
			return NewErrorResult(transpileErr), execCtx
		}
		code = transpiled
	}

	// A sandboxed VM whose JS and native recursion are bounded, so a script
	// cannot overflow the Go stack (a fatal, unrecoverable error that would
	// take the whole process down).
	vm, guard, err := newGuardedVM()
	if err != nil {
		return NewErrorResult(NewJsError(ErrorCodeRuntimeError, err.Error())), execCtx
	}
	execCtx.guard = guard

	// Bind input global variable
	if opts.Input == nil {
		opts.Input = make(map[string]interface{})
	}
	// As plain JS data: writes into a Go-backed map would export natively.
	if err := vm.Set("input", guard.toJS(opts.Input)); err != nil {
		return NewErrorResult(NewJsError(ErrorCodeRuntimeError, fmt.Sprintf("failed to set input: %v", err))), execCtx
	}

	// Bind call_tool function
	callToolFunc := execCtx.makeCallToolFunction(vm)
	if err := vm.Set("call_tool", callToolFunc); err != nil {
		return NewErrorResult(NewJsError(ErrorCodeRuntimeError, fmt.Sprintf("failed to set call_tool: %v", err))), execCtx
	}

	// Bind call_tools function (batched fan-out, Spec 096)
	callToolsFunc := execCtx.makeCallToolsFunction(vm)
	if err := vm.Set("call_tools", callToolsFunc); err != nil {
		return NewErrorResult(NewJsError(ErrorCodeRuntimeError, fmt.Sprintf("failed to set call_tools: %v", err))), execCtx
	}

	// Set up timeout enforcement
	timeoutMs := opts.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = 120000 // Default 2 minutes
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()

	// Batch workers dispatch under the execution's timeout context. Assigned
	// before the script goroutine starts, so nothing reads it concurrently.
	//
	// The memory watchdog cancels it too, so an upstream call that an
	// over-budget script is waiting on returns instead of holding the
	// script's heap until the call or the timeout ends.
	runCtx, cancelRun := context.WithCancelCause(timeoutCtx)
	defer cancelRun(nil)
	execCtx.ctx = runCtx

	// Run JavaScript with timeout enforcement
	resultChan := make(chan *Result, 1)
	execCtx.scriptDone = make(chan struct{})

	// The watchdog outlives a timeout: it stops only when the script
	// goroutine does, so a runaway script that keeps allocating after
	// Execute has answered is still stopped.
	if budget := resolveMemoryBudget(opts.MaxMemoryBytes); budget > 0 {
		go watchMemory(vm, budget, memoryBaseline(), execCtx.scriptDone, cancelRun)
	}

	go func() {
		defer close(execCtx.scriptDone)
		resultChan <- executeWithVM(vm, code, execCtx)
	}()

	// Wait for execution or timeout
	select {
	case result := <-resultChan:
		endTime := time.Now()
		execCtx.EndTime = &endTime
		if result.Ok {
			execCtx.Status = "success"
			execCtx.ResultValue = result.Value
		} else {
			execCtx.Status = "error"
			execCtx.ErrorDetails = result.Error
		}
		return result, execCtx
	case <-timeoutCtx.Done():
		// Timeout occurred. Stop the VM: without this the goroutine keeps
		// spinning on whatever the script was doing (a busy loop burns a
		// core for the life of the process) and the pool slot it held is
		// released the moment this returns, so nothing else bounds it. The
		// interrupt surfaces inside RunString as *goja.InterruptedError; an
		// upstream call in flight is cancelled through timeoutCtx, which
		// every dispatch path runs under.
		vm.Interrupt("execution timed out")
		endTime := time.Now()
		execCtx.EndTime = &endTime
		execCtx.Status = "timeout"
		return NewErrorResult(NewJsError(ErrorCodeTimeout, "JavaScript execution timed out")), execCtx
	}
}

// executionCtx returns the context batch workers dispatch under. An
// ExecutionContext built outside Execute has none, so fall back to a
// background context rather than dispatching with a nil one.
func (ec *ExecutionContext) executionCtx() context.Context {
	if ec.ctx != nil {
		return ec.ctx
	}
	return context.Background()
}

// executeWithVM runs the JavaScript code in the given VM and returns the result.
//
// An interrupt (Execute's timeout) that lands while RunString is running comes
// back as its error; one that lands while value.Export() is still running
// script code — a getter on the returned object, a toJSON — is raised by goja
// as a PANIC carrying *goja.InterruptedError. This goroutine is the only thing
// standing between that panic and the process, so it recovers and reports a
// timeout instead. Execute has already answered the caller by then; the
// recovered result only keeps the goroutine's exit orderly.
func executeWithVM(vm *goja.Runtime, code string, execCtx *ExecutionContext) (result *Result) {
	defer func() {
		if r := recover(); r != nil {
			if ie, ok := r.(*goja.InterruptedError); ok {
				result = interruptedResult(ie)
				return
			}
			// The stack guards also fire while Export runs script code (a
			// getter), outside any goja try frame.
			switch v := r.(type) {
			case *goja.StackOverflowError:
				result = stackOverflowResult(v)
				return
			case *goja.Exception:
				result = NewErrorResult(NewJsErrorWithStack(ErrorCodeRuntimeError, v.Error(), v.String()))
				return
			case *goja.Object:
				// Not v.String(): that would run script code again.
				result = NewErrorResult(NewJsError(ErrorCodeRuntimeError, "uncaught "+v.ClassName()))
				return
			}
			result = NewErrorResult(NewJsError(ErrorCodeRuntimeError, fmt.Sprintf("script panicked: %v", r)))
		}
	}()
	// The transpiled form of a TypeScript script is checked again.
	if err := checkSourceSize(code); err != nil {
		return sourceTooLargeResult(err)
	}
	// Compile the code first to catch syntax errors
	_, err := goja.Compile("", code, false)
	if err != nil {
		// Extract syntax error details
		if exception, ok := err.(*goja.Exception); ok {
			return NewErrorResult(NewJsErrorWithStack(
				ErrorCodeSyntaxError,
				exception.String(),
				exception.String(),
			))
		}
		return NewErrorResult(NewJsError(ErrorCodeSyntaxError, err.Error()))
	}

	// Execute the code
	value, err := vm.RunString(code)
	if err != nil {
		var ie *goja.InterruptedError
		if errors.As(err, &ie) {
			return interruptedResult(ie)
		}
		var so *goja.StackOverflowError
		if errors.As(err, &so) {
			return stackOverflowResult(so)
		}
		// Extract runtime error details
		if exception, ok := err.(*goja.Exception); ok {
			stack := exception.String() // Stack trace is included in the exception string
			return NewErrorResult(NewJsErrorWithStack(
				ErrorCodeRuntimeError,
				exception.Error(),
				stack,
			))
		}
		return NewErrorResult(NewJsError(ErrorCodeRuntimeError, err.Error()))
	}

	// Export the result to Go value, within the native depth budget.
	exported, err := execCtx.guard.exportResult(value)
	switch {
	case errors.Is(err, errExportCycle):
		return NewErrorResult(NewJsError(ErrorCodeSerializationError,
			"result must be JSON-serializable: it "+errExportCycle.Error()))
	case errors.Is(err, errExportTooLarge):
		return NewErrorResult(NewJsError(ErrorCodeSerializationError, "result is "+errExportTooLarge.Error()))
	case err != nil:
		return NewErrorResult(NewJsError(ErrorCodeSerializationError,
			fmt.Sprintf("result is nested too deeply to export: RangeError: %s", stackOverflowMessage)))
	}

	// Validate JSON serializability
	if err := validateSerializable(exported); err != nil {
		return NewErrorResult(NewJsError(ErrorCodeSerializationError, err.Error()))
	}

	return NewSuccessResult(exported)
}

// stackOverflowResult reports a script stopped by the JS call-depth limit
// (maxCallStackDepth). goja raises it as an uncatchable error whose own
// message is empty, so the message is given here.
func stackOverflowResult(so *goja.StackOverflowError) *Result {
	return NewErrorResult(NewJsErrorWithStack(ErrorCodeRuntimeError,
		fmt.Sprintf("RangeError: %s (call depth limit %d)", stackOverflowMessage, maxCallStackDepth),
		so.String()))
}

// regexMatchTimeout bounds a single regexp2 match. vm.Interrupt is only
// checked by goja's interpreter loop, never inside a native call, so without
// it a catastrophically backtracking regex (goja hands any pattern RE2 cannot
// run, e.g. one with a backreference, to regexp2) ignores the execution
// timeout and keeps a core busy for practically ever after Execute has
// answered. A timed-out match reads as "no match" to the script (goja drops
// regexp2's timeout error), so a legitimate pattern that needs more than a
// second on its input also answers false; the interrupt then lands at the
// next instruction.
//
// The deadline is per match. A global regex (replace, match, matchAll, split)
// runs all its matches from one native loop that never checks the interrupt,
// so a pattern whose every match stays under the deadline can still outlive
// the execution timeout. Routing those loops through the interpreter (by
// redefining RegExp.prototype.exec) closes that, but goja's generic regex
// path is quadratic for split and mis-reports some captures, so it is not
// used; closing it needs interrupt checks inside goja.
//
// regexp2 reads DefaultMatchTimeout when a pattern is compiled and the knob is
// process-wide, so it also bounds the tokenizer's patterns (tiktoken), whose
// per-match work is tiny next to a second.
const regexMatchTimeout = time.Second

func init() {
	regexp2.DefaultMatchTimeout = regexMatchTimeout
}

// DefaultMaxMemoryBytes is the heap growth an execution may cause when
// ExecutionOptions.MaxMemoryBytes is 0. goja has no heap limit of its own.
const DefaultMaxMemoryBytes int64 = 256 << 20

// memoryCheckInterval is how often the watchdog samples the heap.
const memoryCheckInterval = 10 * time.Millisecond

// forcedGCInterval is the shortest gap between two collections one watchdog
// forces to tell live memory from garbage.
const forcedGCInterval = 100 * time.Millisecond

const heapObjectsMetric = "/memory/classes/heap/objects:bytes"

var errMemoryLimit = errors.New("memory budget exceeded")

func resolveMemoryBudget(opt int64) int64 {
	if opt == 0 {
		return DefaultMaxMemoryBytes
	}
	return opt
}

// heapObjectBytes is the process heap held by objects, live or not yet swept.
func heapObjectBytes() uint64 {
	sample := []metrics.Sample{{Name: heapObjectsMetric}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return sample[0].Value.Uint64()
}

// memoryBaseline is the heap an execution's budget is measured from, taken
// right after a collection. Neither the current object bytes (which hold
// garbage from earlier work until it is swept) nor the live figure of the last
// collection (which may still count an execution that has since finished) is
// a fair start: either hands the script extra headroom once that memory is
// collected. The collection costs a few milliseconds per execution.
func memoryBaseline() uint64 {
	runtime.GC()
	return heapObjectBytes()
}

// watchMemory interrupts vm once the heap has grown more than budget past
// baseline, and returns when done closes.
//
// This is a best-effort guard, not an exact per-script cap. goja keeps no
// per-VM accounting, so the measure is the process heap: an execution running
// beside another that allocates heavily can be stopped for memory it did not
// take. vm.Interrupt cannot abort a native call either, so one built-in
// that allocates a lot in a single step (a huge String.prototype.repeat or
// ArrayBuffer) completes before the script is stopped at its next
// instruction. What it does guarantee is that a script cannot keep growing
// the heap, step after step, until the timeout.
func watchMemory(vm *goja.Runtime, budget int64, baseline uint64, done <-chan struct{}, cancelRun context.CancelCauseFunc) {
	limit := baseline + uint64(budget)
	ticker := time.NewTicker(memoryCheckInterval)
	defer ticker.Stop()
	var lastGC time.Time
	overAfterGC := 0
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
		}
		if heapObjectBytes() <= limit {
			overAfterGC = 0
			continue
		}
		// The sample counts garbage not yet swept; only a collection says
		// what is live. It runs only on this suspicion path, and at most once
		// per forcedGCInterval, so a script that churns through short-lived
		// values is neither mistaken for one that keeps them nor able to make
		// the whole process collect every tick.
		if time.Since(lastGC) < forcedGCInterval {
			continue
		}
		runtime.GC()
		lastGC = time.Now()
		if heapObjectBytes() <= limit {
			overAfterGC = 0
			continue
		}
		// Values allocated while a collection is marking survive it even if
		// already dropped, so one post-GC sample over the limit can still be
		// churn. Two consecutive collections over it, at least
		// forcedGCInterval apart, are taken as memory being kept: a heuristic,
		// since floating garbage per collection is bounded only by what the
		// script allocates during one mark phase.
		overAfterGC++
		if overAfterGC < 2 {
			continue
		}
		// Interrupt first: the cancelled call then returns into a script
		// whose next instruction already stops it, so the script cannot see
		// the call fail and finish before the interrupt is installed.
		vm.Interrupt(errMemoryLimit)
		cancelRun(errMemoryLimit)
		return
	}
}

// interruptedResult reports why the VM was interrupted: the memory watchdog
// names itself through the interrupt value; anything else is Execute's
// timeout. Keying on the value, not on a flag the watchdog sets, means a
// script that finished before the interrupt reached it keeps its result.
func interruptedResult(ie *goja.InterruptedError) *Result {
	if ie.Value() == errMemoryLimit {
		return NewErrorResult(NewJsError(ErrorCodeMemoryLimit, "JavaScript execution exceeded its memory budget"))
	}
	if ie.Value() == errProtoCycleUnbroken {
		return NewErrorResult(NewJsError(ErrorCodeRuntimeError, "JavaScript execution stopped: "+errProtoCycleUnbroken.Error()))
	}
	return NewErrorResult(NewJsError(ErrorCodeTimeout, "JavaScript execution timed out"))
}

// setupSandbox configures the VM to prevent access to restricted APIs
func setupSandbox(vm *goja.Runtime) {
	// Disable require() - prevent module loading
	vm.Set("require", goja.Undefined())

	// Disable setTimeout/setInterval - prevent async operations
	vm.Set("setTimeout", goja.Undefined())
	vm.Set("setInterval", goja.Undefined())

	// Disable clearTimeout/clearInterval
	vm.Set("clearTimeout", goja.Undefined())
	vm.Set("clearInterval", goja.Undefined())

	// Note: Goja does not provide filesystem, network, or process access by default
	// so we don't need to explicitly block those
}

// errorEnvelope builds the {ok:false, error:{code, message}} value both
// call_tool() and call_tools() hand back to scripts.
func errorEnvelope(code ErrorCode, message string) map[string]interface{} {
	return map[string]interface{}{
		"ok": false,
		"error": map[string]interface{}{
			"code":    string(code),
			"message": message,
		},
	}
}

// successEnvelope builds the {ok:true, result} value both host functions hand
// back to scripts.
func successEnvelope(result interface{}) map[string]interface{} {
	return map[string]interface{}{
		"ok":     true,
		"result": result,
	}
}

// checkDispatchGates runs the scope gates a tool call must pass before it may
// be dispatched — allow-list/profile, agent-token server scope, permission
// tier — and returns the error envelope of the first failure (nil when the
// call may proceed) plus the permission tier the call requires.
//
// The gates are pure: the budget check and the updateMaxPermissionLevel side
// effect stay with the callers, because the batch path accounts for both
// across a whole batch before dispatching any of it.
func (ec *ExecutionContext) checkDispatchGates(serverName, toolName string) (gateErr map[string]interface{}, requiredPerm string) {
	var gate ToolGate
	gateErr, requiredPerm, gate = ec.resolveDispatchGates(serverName, toolName, nil)
	// Nothing is dispatched here: give back what the gate holds.
	releaseGate(gate)
	return gateErr, requiredPerm
}

// reportAuthzRefusal hands one refusal to the host's observer (Spec 107
// T104). It is the ONLY reporting seam: resolveDispatchGates calls it on
// every refusing return, once, so a refusal is never re-reported by the
// completion path (which a refused call never reaches). nil observer = no-op.
func (ec *ExecutionContext) reportAuthzRefusal(serverName, toolName string, code ErrorCode, message, requiredPerm string, args map[string]interface{}, blockReason string) {
	if ec.authzObserver == nil {
		return
	}
	ec.authzObserver.ObserveAuthzGate(AuthzGateReport{
		Ctx:             ec.executionCtx(),
		ParentID:        ec.parentID,
		ServerName:      serverName,
		ToolName:        toolName,
		CanonicalTarget: serverName + ":" + toolName,
		Denied:          true,
		Code:            code,
		Message:         message,
		RequiredPerm:    requiredPerm,
		Arguments:       stripAuthInjectedArgs(args),
		BlockReason:     blockReason,
	})
}

// authInjectedArgPrefix mirrors security.StripInternalArgs' prefix (the
// `_auth_*` activity-metadata keys, Spec 028) without importing
// internal/security into the sandbox package.
const authInjectedArgPrefix = "_auth_"

// stripAuthInjectedArgs returns args without any `_auth_`-prefixed key. It
// never mutates the input; when nothing is stripped it returns a shallow
// copy so the report cannot alias the script's live map either.
func stripAuthInjectedArgs(args map[string]interface{}) map[string]interface{} {
	if args == nil {
		return nil
	}
	out := make(map[string]interface{}, len(args))
	for k, v := range args {
		if strings.HasPrefix(k, authInjectedArgPrefix) {
			continue
		}
		out[k] = v
	}
	return out
}

// resolveDispatchGates is checkDispatchGates plus the ToolGate the tier
// lookup captured (nil unless ToolGateFunc is wired and answered one). The
// gate is returned only for a call that passed every check: the dispatch
// that follows consumes it so the call runs on the read that authorized it
// (Spec 105 FR-009; codex r9 I1).
//
// args is the call's argument map, reported (stripped of `_auth_*` keys) to
// the AuthzObserver on a refusal; nil is accepted.
func (ec *ExecutionContext) resolveDispatchGates(serverName, toolName string, args map[string]interface{}) (gateErr map[string]interface{}, requiredPerm string, gate ToolGate) {
	// Check allowed servers. When restrictToAllowed is set (active Spec 057
	// profile), the map is enforced even when empty — an empty effective set
	// means "deny everything". Otherwise an empty map means "no restriction".
	//
	// Spec 105 FR-010 gap G7: when this execution carries a real agent
	// token, the profile-derived allowedServerMap and the token's OWN server
	// scope are two independent restrictions on the SAME effective set
	// (profile ∩ token) and must answer with ONE refusal regardless of
	// which one excludes a given server — a server inside the profile pin
	// but outside the token, and a server outside BOTH (or nonexistent),
	// must be indistinguishable. Evaluate both before returning either error
	// so the ONE body always used for an agent caller (ErrorCodeAccessDenied)
	// is what a bare profile-map miss also gets.
	//
	// "carries a real agent token" is NOT "authInfo != nil": mcp_code_
	// execution.go's applyProfileScopeToExecution populates AuthInfo for
	// EVERY authenticated caller, administrators included (an HTTP admin's
	// AuthInfo.Type is "admin"/"admin_user"). Routing an admin through the
	// agent-only branch above would rename a profile-only exclusion's
	// wording to the token-scope body even though the admin holds no token
	// to conflate it with — a caller-kind regression codex round-1 review
	// caught. isAdmin() is the same short-circuit CanAccessServer and
	// HasPermission already apply internally. Administrators — real ones
	// (authInfo.isAdmin()) and the stdio/in-process caller that carries no
	// AuthInfo at all (authInfo == nil) — both fall through to the
	// profile-only branch below, unchanged from pre-105.
	profileDenies := (ec.restrictToAllowed || len(ec.allowedServerMap) > 0) && !ec.allowedServerMap[serverName]
	// The typed block_reason is recorded only when the PROFILE excluded the
	// server (profileDenies). The refusal text is unchanged either way
	// (Spec 105 G7); a legacy token whose own server list is the only thing
	// excluding it keeps an empty reason (the Spec 105 out-of-scope row).
	scopeReason := ""
	// Keyed on restrictToAllowed, which only the profile path sets: a
	// caller-supplied options.allowed_servers with no profile is not a
	// profile refusal. When a profile IS active the merged (profile ∩ caller)
	// set cannot say which side excluded the server; it stays profile-labeled.
	if profileDenies && ec.restrictToAllowed {
		scopeReason = string(profile.BlockReasonServerScope)
	}
	if ec.authInfo != nil && !ec.authInfo.isAdmin() {
		if profileDenies || !ec.authInfo.CanAccessServer(serverName) {
			message := fmt.Sprintf("token does not have access to server '%s'", serverName)
			ec.reportAuthzRefusal(serverName, toolName, ErrorCodeAccessDenied, message, "", args, scopeReason)
			return errorEnvelope(ErrorCodeAccessDenied, message), "", nil
		}
	} else if profileDenies {
		message := fmt.Sprintf("server not allowed: %s", serverName)
		ec.reportAuthzRefusal(serverName, toolName, ErrorCodeServerNotAllowed, message, "", args, scopeReason)
		return errorEnvelope(ErrorCodeServerNotAllowed, message), "", nil
	}

	// Determine required permission via annotation lookup. The gate-capturing
	// form is the ONE read of the nested call: its tier decides the checks
	// below and its gate is what the dispatch runs on.
	requiredPerm = "read" // Default to read
	lookedUp := false
	switch {
	case ec.toolGateFunc != nil:
		requiredPerm, gate = ec.toolGateFunc(serverName, toolName, args)
		lookedUp = true
	case ec.toolAnnotationFunc != nil:
		requiredPerm = ec.toolAnnotationFunc(serverName, toolName)
		lookedUp = true
	}
	if lookedUp {
		// Spec 105 FR-009 (research D4): an identity the lookup could not
		// resolve on a known server has no tier to hold, so the refusal is
		// decided BEFORE HasPermission — which an administrator AuthInfo
		// always passes — and BEFORE the nil-AuthInfo return below, so a
		// stdio / in-process caller that carries no AuthInfo at all is held
		// to the same identity rule as every HTTP caller. It answers with the
		// permission envelope, never with an upstream's own "tool not found".
		if requiredPerm == PermissionTierUnresolved {
			message := fmt.Sprintf("permission denied: tool '%s:%s' cannot be resolved against the current tool list of server '%s' (undiscovered or stale name), so no permission tier applies to it",
				serverName, toolName, serverName)
			releaseGate(gate)
			ec.reportAuthzRefusal(serverName, toolName, ErrorCodePermissionDenied, message, requiredPerm, args, "")
			return errorEnvelope(ErrorCodePermissionDenied, message), "", nil
		}
		if refusal, ok := gate.(interface{ ProfilePolicyRefusal() string }); ok {
			if message := refusal.ProfilePolicyRefusal(); message != "" {
				// The typed reason comes from a SECOND optional method so the
				// refusal never depends on it (Spec 108 FR-029): a gate that
				// only implements ProfilePolicyRefusal still refuses.
				blockReason := ""
				if typed, ok := gate.(interface{ ProfilePolicyBlockReason() string }); ok {
					blockReason = typed.ProfilePolicyBlockReason()
				}
				ec.reportAuthzRefusal(serverName, toolName, ErrorCodeAccessDenied, message, requiredPerm, args, blockReason)
				return errorEnvelope(ErrorCodeAccessDenied, message), "", nil
			}
		}
	}

	// No AuthInfo (stdio / in-process administrator): no permission tier to
	// check, and no tier reported for the max-permission tracking either —
	// exactly as before the identity check moved above this return.
	if ec.authInfo == nil {
		return nil, "", gate
	}

	if !ec.authInfo.HasPermission(requiredPerm) {
		releaseGate(gate)
		message := fmt.Sprintf("token does not have '%s' permission for tool '%s:%s'", requiredPerm, serverName, toolName)
		ec.reportAuthzRefusal(serverName, toolName, ErrorCodePermissionDenied, message, requiredPerm, args, "")
		return errorEnvelope(ErrorCodePermissionDenied, message), "", nil
	}

	return nil, requiredPerm, gate
}

// makeCallToolFunction creates the call_tool() function bound to this execution context
func (ec *ExecutionContext) makeCallToolFunction(vm *goja.Runtime) func(goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		// Extract arguments: call_tool(serverName, toolName, args)
		if len(call.Arguments) < 3 {
			return ec.guard.toJS(errorEnvelope(ErrorCodeInvalidArgs, "call_tool requires 3 arguments: serverName, toolName, args"))
		}

		serverName := call.Arguments[0].String()
		toolName := call.Arguments[1].String()

		// Parse args (must be an object)
		argsValue := ec.guard.exportArgs(call.Arguments[2])
		args, ok := argsValue.(map[string]interface{})
		if !ok {
			return ec.guard.toJS(errorEnvelope(ErrorCodeInvalidArgs, "args must be an object"))
		}

		// Check max_tool_calls limit
		if ec.maxToolCalls > 0 && len(ec.ToolCalls) >= ec.maxToolCalls {
			return ec.guard.toJS(errorEnvelope(ErrorCodeMaxToolCallsExceeded,
				fmt.Sprintf("exceeded max tool calls limit: %d", ec.maxToolCalls)))
		}

		gateErr, requiredPerm, gate := ec.resolveDispatchGates(serverName, toolName, args)
		if gateErr != nil {
			return ec.guard.toJS(gateErr)
		}
		if requiredPerm != "" {
			// Track highest permission level
			ec.updateMaxPermissionLevel(requiredPerm)
		}

		// Record tool call start
		record := ToolCallRecord{
			ServerName: serverName,
			ToolName:   toolName,
			Arguments:  args,
			StartTime:  time.Now(),
		}

		// Call the upstream tool under the execution's timeout context so a
		// call still in flight when the script is cut off is cancelled with
		// it, exactly as call_tools() batch workers already are — and on the
		// gate the checks above were decided from, so the dispatch never
		// takes a second read of its own.
		result, err := dispatchTool(ec.executionCtx(), ec.toolCaller, serverName, toolName, args, gate)

		// Record duration
		record.DurationMs = time.Since(record.StartTime).Milliseconds()

		if err != nil {
			// Tool call failed
			record.Success = false
			record.ErrorDetail = err.Error()
			ec.ToolCalls = append(ec.ToolCalls, record)

			return ec.guard.toJS(errorEnvelope(ErrorCodeUpstreamError, err.Error()))
		}

		// Tool call succeeded
		record.Success = true

		// Expose the result under its wire (JSON) shape rather than the live Go
		// value: goja would otherwise surface Go field names and exported methods.
		plain, nerr := normalizeToolResult(result)
		if nerr != nil {
			record.Success = false
			record.ErrorDetail = nerr.Error()
			ec.ToolCalls = append(ec.ToolCalls, record)

			return ec.guard.toJS(errorEnvelope(ErrorCodeSerializationError,
				"tool result is not JSON-serializable: "+nerr.Error()))
		}

		record.Result = plain
		ec.ToolCalls = append(ec.ToolCalls, record)

		return ec.guard.toJS(successEnvelope(plain))
	}
}

// Limits for call_tools() batches (Spec 096).
const (
	// batchMaxRequests caps a single batch so one script cannot fan out
	// without bound.
	batchMaxRequests = 100
	// batchMinParallel / batchMaxParallel bound the effective worker count,
	// whatever the config or the script asks for.
	batchMinParallel = 1
	batchMaxParallel = 32
	// batchDefaultParallel applies when neither the config nor the batch
	// specifies a concurrency.
	batchDefaultParallel = 8
)

// batchRequest is one validated element of a call_tools() batch.
type batchRequest struct {
	server string
	tool   string
	args   map[string]interface{}
	// gate is the ToolGate the pre-dispatch pass captured for this element
	// (nil when none); the worker dispatches on it.
	gate ToolGate
}

// makeCallToolsFunction creates the call_tools() function bound to this
// execution context. The closure runs on the script goroutine: it parses and
// gates every element there, dispatches the survivors through a bounded worker
// pool, and converts the assembled slots back into VM values only after the
// workers have joined — the VM is owned by this goroutine alone.
func (ec *ExecutionContext) makeCallToolsFunction(vm *goja.Runtime) func(goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		requests, maxParallel, err := parseBatchCall(ec.guard, call)
		if err != nil {
			// A malformed batch is a single envelope, never a throw: scripts
			// handle call_tools failures the same way they handle call_tool
			// failures.
			return ec.guard.toJS(errorEnvelope(ErrorCodeInvalidArgs, err.Error()))
		}

		return ec.guard.toJS(ec.runBatch(requests, maxParallel))
	}
}

// parseBatchCall validates the call_tools(requests, options) arguments,
// returning the requests in input order and the per-batch max_parallel
// override (0 when absent). Any problem invalidates the WHOLE call — nothing
// is dispatched and no budget is consumed — and names the first offending
// element.
func parseBatchCall(guard *nativeGuard, call goja.FunctionCall) (requests []batchRequest, maxParallel int, err error) {
	if len(call.Arguments) < 1 {
		return nil, 0, fmt.Errorf("call_tools requires 1 argument: requests (an array of {server, tool, args})")
	}

	rawRequests, ok := guard.exportArgs(call.Arguments[0]).([]interface{})
	if !ok {
		return nil, 0, fmt.Errorf("call_tools: requests must be an array of {server, tool, args}")
	}
	if len(rawRequests) > batchMaxRequests {
		return nil, 0, fmt.Errorf("call_tools: batch of %d exceeds the maximum of %d requests", len(rawRequests), batchMaxRequests)
	}

	maxParallel, err = parseBatchOptions(guard, call)
	if err != nil {
		return nil, 0, err
	}

	requests = make([]batchRequest, 0, len(rawRequests))
	for i, raw := range rawRequests {
		// A sparse array hole exports as nil, so holes fail this check too.
		element, ok := raw.(map[string]interface{})
		if !ok {
			return nil, 0, fmt.Errorf("call_tools: element %d: must be an object with server and tool", i)
		}

		server, ok := element["server"].(string)
		if !ok || server == "" {
			return nil, 0, fmt.Errorf("call_tools: element %d: server must be a non-empty string", i)
		}
		tool, ok := element["tool"].(string)
		if !ok || tool == "" {
			return nil, 0, fmt.Errorf("call_tools: element %d: tool must be a non-empty string", i)
		}

		args := map[string]interface{}{}
		if rawArgs, present := element["args"]; present {
			args, ok = rawArgs.(map[string]interface{})
			if !ok {
				return nil, 0, fmt.Errorf("call_tools: element %d: args must be an object", i)
			}
		}

		requests = append(requests, batchRequest{server: server, tool: tool, args: args})
	}

	return requests, maxParallel, nil
}

// parseBatchOptions reads the optional second argument of call_tools().
// Returns 0 when no override was supplied. Unknown keys are ignored.
func parseBatchOptions(guard *nativeGuard, call goja.FunctionCall) (int, error) {
	if len(call.Arguments) < 2 {
		return 0, nil
	}

	// Passing undefined/null for a trailing optional argument means "no
	// options", the way JavaScript callers expect.
	arg := call.Arguments[1]
	if arg == nil || goja.IsUndefined(arg) || goja.IsNull(arg) {
		return 0, nil
	}

	// Only max_parallel is read (an own enumerable property, as an export of
	// the object would name it); the other keys are ignored without being
	// exported, so an option the script made huge costs nothing here.
	options, ok := arg.(*goja.Object)
	if !ok || !exportsAsMap(options) {
		return 0, fmt.Errorf("call_tools: options must be an object")
	}
	names, _ := guard.ownKeys(options)
	present := false
	for _, k := range names {
		if k == "max_parallel" {
			present = true
			break
		}
	}
	if !present {
		return 0, nil
	}
	// A number, or a Number object; anything else is rejected without being
	// exported (an array of any length would be).
	var value interface{}
	switch v := options.Get("max_parallel").(type) {
	case *goja.Object:
		if objectKind(v) == "primitiveValueObject" {
			value = v.Export()
		}
	case nil:
	default:
		value = v.Export()
	}

	maxParallel, ok := batchOptionInt(value)
	if !ok {
		return 0, fmt.Errorf("call_tools: options.max_parallel must be an integer")
	}
	if maxParallel < batchMinParallel || maxParallel > batchMaxParallel {
		return 0, fmt.Errorf("call_tools: options.max_parallel must be between %d and %d, got %d",
			batchMinParallel, batchMaxParallel, maxParallel)
	}
	return maxParallel, nil
}

// batchOptionInt accepts the numeric shapes goja exports: int64 for integral
// numbers, float64 otherwise. A fractional value is rejected rather than
// truncated, so 2.5 never silently becomes 2.
func batchOptionInt(value interface{}) (int, bool) {
	switch v := value.(type) {
	case int64:
		return int(v), true
	case int:
		return v, true
	case float64:
		if v != math.Trunc(v) {
			return 0, false
		}
		return int(v), true
	default:
		return 0, false
	}
}

// effectiveMaxParallel resolves the worker bound for one batch:
// per-batch override > ExecutionOptions.MaxParallel (the configured default) >
// built-in default, always clamped to the supported range.
func (ec *ExecutionContext) effectiveMaxParallel(override int) int {
	value := batchDefaultParallel
	switch {
	case override > 0:
		value = override
	case ec.maxParallel > 0:
		value = ec.maxParallel
	}

	if value < batchMinParallel {
		return batchMinParallel
	}
	if value > batchMaxParallel {
		return batchMaxParallel
	}
	return value
}

// runBatch enforces, dispatches and assembles one call_tools() batch. It runs
// on the script goroutine; only the dispatch itself is concurrent.
func (ec *ExecutionContext) runBatch(requests []batchRequest, maxParallelOverride int) []interface{} {
	slots := make([]interface{}, len(requests))
	records := make([]ToolCallRecord, len(requests))
	perms := make([]string, len(requests))
	dispatch := make([]int, 0, len(requests))
	// Until the accepted elements are handed to the workers, a panic in this
	// pass gives back what their gates hold (policy limit units, Spec 149
	// FR-055); from the hand-off on, each dispatch settles its own gate.
	handedOff := false
	defer func() {
		if !handedOff {
			for _, i := range dispatch {
				releaseGate(requests[i].gate)
			}
		}
	}()

	// Pre-dispatch pass, in input order, with the same check order a lone
	// call_tool() uses: budget first, then the scope gates. The budget of
	// element k counts the calls already recorded plus the elements this batch
	// has accepted so far — a script-local count, so it cannot race, and every
	// accepted element is guaranteed exactly one record at the join.
	for i, req := range requests {
		if ec.maxToolCalls > 0 && len(ec.ToolCalls)+len(dispatch) >= ec.maxToolCalls {
			slots[i] = errorEnvelope(ErrorCodeMaxToolCallsExceeded,
				fmt.Sprintf("exceeded max tool calls limit: %d", ec.maxToolCalls))
			continue
		}

		gateErr, requiredPerm, gate := ec.resolveDispatchGates(req.server, req.tool, req.args)
		if gateErr != nil {
			slots[i] = gateErr
			continue
		}

		perms[i] = requiredPerm
		requests[i].gate = gate
		dispatch = append(dispatch, i)
	}

	if len(dispatch) == 0 {
		return slots
	}

	handedOff = true
	ec.dispatchBatch(requests, dispatch, slots, records, ec.effectiveMaxParallel(maxParallelOverride))

	// Execution state is script-goroutine-only, so the records the workers
	// produced are folded in here, in input order, after the join.
	for _, i := range dispatch {
		ec.ToolCalls = append(ec.ToolCalls, records[i])
		if perms[i] != "" {
			ec.updateMaxPermissionLevel(perms[i])
		}
	}

	return slots
}

// dispatchBatch runs the accepted elements through a bounded worker pool and
// returns once every worker has finished. Each worker writes only into the
// slot and record cells its own index owns, so no locking is needed and the
// WaitGroup publishes the writes to the script goroutine.
func (ec *ExecutionContext) dispatchBatch(requests []batchRequest, dispatch []int, slots []interface{}, records []ToolCallRecord, workers int) {
	if workers > len(dispatch) {
		workers = len(dispatch)
	}

	// The queue is prefilled and closed before any worker starts: there is no
	// producer to outlive the pool and nothing to deadlock on.
	indices := make(chan int, len(dispatch))
	for _, i := range dispatch {
		indices <- i
	}
	close(indices)

	ctx := ec.executionCtx()
	caller := ec.toolCaller

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range indices {
				slots[i], records[i] = dispatchBatchElement(ctx, caller, requests[i])
			}
		}()
	}

	// Unconditional join: the script goroutine never touches the cells while a
	// worker is alive, cancellation included.
	wg.Wait()
}

// dispatchBatchElement performs one upstream call for a batch and returns the
// slot the script sees plus the record the execution keeps. It touches no
// execution state, so it is safe to run on a worker goroutine.
func dispatchBatchElement(ctx context.Context, caller ToolCaller, req batchRequest) (map[string]interface{}, ToolCallRecord) {
	record := ToolCallRecord{
		ServerName: req.server,
		ToolName:   req.tool,
		Arguments:  req.args,
		StartTime:  time.Now(),
	}

	// A cancelled execution still owes every accepted element a slot and a
	// record — and, for a real ToolCaller, exactly the paired `authz allow`
	// + `tool_call` audit lines every other allowed dispatch gets (round-2
	// cross-review finding, PR-D): this pre-dispatch pass already made the
	// allow decision (runBatch's gate loop, above), and the ONLY place that
	// decision is written to the audit sink is inside the real ToolCaller's
	// dispatch bridge (upstreamToolCaller.callTool installs the
	// audit.Attempt and writes `authz allow` before ever touching the
	// network). Short-circuiting here on ctx.Err() — as this used to, to
	// avoid a doomed dispatch — skipped that bridge entirely, so an element
	// whose worker reached the queue after the execution context expired
	// produced ZERO audit lines, violating `#authz == #pre-dispatch
	// decisions` under load. This always calls dispatchTool, exactly like
	// the lone call_tool() path (makeCallToolFunction) already does with no
	// such short-circuit: a well-behaved ToolCaller (the real
	// upstreamToolCaller, or a managed client's transport) itself checks
	// ctx and returns promptly without doing real upstream work — the
	// audit-attempt bridge simply has to run first.
	result, err := dispatchTool(ctx, caller, req.server, req.tool, req.args, req.gate)
	record.DurationMs = time.Since(record.StartTime).Milliseconds()

	if err != nil {
		record.ErrorDetail = err.Error()
		return errorEnvelope(ErrorCodeUpstreamError, err.Error()), record
	}

	// Expose the result under its wire (JSON) shape rather than the live Go
	// value, exactly as the lone call_tool() path does.
	plain, nerr := normalizeToolResult(result)
	if nerr != nil {
		record.ErrorDetail = nerr.Error()
		return errorEnvelope(ErrorCodeSerializationError,
			"tool result is not JSON-serializable: "+nerr.Error()), record
	}

	record.Success = true
	record.Result = plain
	return successEnvelope(plain), record
}

// normalizeToolResult converts an upstream tool result into its JSON wire shape
// so scripts see the documented field names (content[0].text) instead of Go
// struct fields, and custom MarshalJSON semantics are preserved.
func normalizeToolResult(v interface{}) (interface{}, error) {
	if v == nil {
		return nil, nil
	}

	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}

	var plain interface{}
	if err := json.Unmarshal(data, &plain); err != nil {
		return nil, err
	}
	return plain, nil
}

// validateSerializable checks if a value can be JSON-serialized
func validateSerializable(value interface{}) error {
	// Attempt JSON marshaling
	_, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("result must be JSON-serializable: %w", err)
	}
	return nil
}

// permissionRank maps permission tiers to numeric rank for comparison.
var permissionRank = map[string]int{
	"read":        1,
	"write":       2,
	"destructive": 3,
}

// updateMaxPermissionLevel tracks the highest permission level used during execution.
func (ec *ExecutionContext) updateMaxPermissionLevel(perm string) {
	if permissionRank[perm] > permissionRank[ec.maxPermissionLevel] {
		ec.maxPermissionLevel = perm
	}
}

// GetMaxPermissionLevel returns the highest permission level used during execution.
func (ec *ExecutionContext) GetMaxPermissionLevel() string {
	return ec.maxPermissionLevel
}
