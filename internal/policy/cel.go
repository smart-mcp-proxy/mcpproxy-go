package policy

import (
	"fmt"
	"math"
	"sync"

	"cel.dev/cel-go/cel"
	celast "cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/cost"
	"cel.dev/cel-go/common/types"
)

// CEL conditions (spec "CEL conditions", research R11). The environment has
// exactly four variables and the standard library: no clock, no network, no
// file access, no extensions and no custom functions.
const (
	// celCostLimit is the run-time cost limit of one `when` evaluation. An
	// expression that reaches it is unevaluable (FR-013).
	celCostLimit = 10_000
	// celMaxRecursion bounds the parser's nesting depth.
	celMaxRecursion = 64
)

// The variables a `when` expression sees.
const (
	celVarArgs    = "args"
	celVarTool    = "tool"
	celVarSubject = "subject"
	celVarProfile = "profile"
)

var (
	celEnvOnce sync.Once
	celEnvVal  *cel.Env
	celEnvErr  error
)

func celEnv() (*cel.Env, error) {
	celEnvOnce.Do(func() {
		celEnvVal, celEnvErr = cel.NewEnv(
			cel.Variable(celVarArgs, cel.MapType(cel.StringType, cel.DynType)),
			cel.Variable(celVarTool, cel.MapType(cel.StringType, cel.DynType)),
			cel.Variable(celVarSubject, cel.MapType(cel.StringType, cel.StringType)),
			cel.Variable(celVarProfile, cel.StringType),
			cel.CrossTypeNumericComparisons(true),
			cel.ParserRecursionLimit(celMaxRecursion),
			cel.ParserExpressionSizeLimit(MaxCELLength),
			cel.ASTValidators(cel.ValidateRegexLiterals()),
		)
	})
	return celEnvVal, celEnvErr
}

// celProgram is a compiled, type-checked `when` expression, built once per
// revision (Compile) and shared by every call.
type celProgram struct {
	src string
	prg cel.Program
	// readsIdentity: the expression reads `subject` or `profile`, so it can
	// decide differently for an anonymous caller (FR-018 (iii)).
	readsIdentity bool
}

// compileCEL parses, type-checks and cost-estimates one expression. It is
// the validator's check (FR-015) and the compiler's: a non-boolean result,
// an unknown variable or function, or an expression whose minimum cost is
// already over the run-time limit is an error.
func compileCEL(src string) (*celProgram, error) {
	if len(src) > MaxCELLength {
		return nil, fmt.Errorf("the CEL condition is %d characters; at most %d", len(src), MaxCELLength)
	}
	env, err := celEnv()
	if err != nil {
		return nil, fmt.Errorf("CEL environment: %w", err)
	}
	ast, iss := env.Compile(src)
	if iss != nil && iss.Err() != nil {
		return nil, iss.Err()
	}
	if !ast.OutputType().IsExactType(cel.BoolType) {
		return nil, fmt.Errorf("the condition must be boolean, it is %s; compare the value, for example `args.force == true`", ast.OutputType())
	}
	if err := regexPatternsLiteral(ast); err != nil {
		return nil, err
	}
	est, err := env.EstimateCost(ast, celSizeEstimator{})
	if err != nil {
		return nil, fmt.Errorf("cost estimate: %w", err)
	}
	if est.Min > celCostLimit {
		return nil, fmt.Errorf("the condition costs at least %d to evaluate; the limit is %d", est.Min, celCostLimit)
	}
	prg, err := env.Program(ast, cel.CostLimit(celCostLimit), cel.EvalOptions(cel.OptOptimize))
	if err != nil {
		return nil, err
	}
	p := &celProgram{src: src, prg: prg}
	for _, r := range ast.NativeRep().ReferenceMap() {
		if r != nil && (r.Name == celVarSubject || r.Name == celVarProfile) {
			p.readsIdentity = true
		}
	}
	return p, nil
}

// regexPatternsLiteral refuses a `matches` call whose pattern is not a
// string literal: a pattern taken from the arguments would be compiled per
// call, outside the cost limit. Literal patterns are compiled once, with the
// program, and must be valid (cel.ValidateRegexLiterals).
func regexPatternsLiteral(a *cel.Ast) error {
	var bad error
	celast.PreOrderVisit(a.NativeRep().Expr(), celast.NewExprVisitor(func(e celast.Expr) {
		if bad != nil || e.Kind() != celast.CallKind {
			return
		}
		call := e.AsCall()
		if call.FunctionName() != "matches" {
			return
		}
		args := call.Args()
		pattern := celast.Expr(nil)
		if call.IsMemberFunction() && len(args) == 1 {
			pattern = args[0]
		} else if !call.IsMemberFunction() && len(args) == 2 {
			pattern = args[1]
		}
		if pattern == nil || pattern.Kind() != celast.LiteralKind {
			bad = fmt.Errorf("matches() takes only a string literal pattern")
		}
	}))
	return bad
}

// celSizeEstimator leaves every size to the default strategy.
type celSizeEstimator struct{}

func (celSizeEstimator) EstimateSize(cost.AstNode) *cost.SizeEstimate { return nil }
func (celSizeEstimator) EstimateCallCost(string, string, *cost.AstNode, []cost.AstNode) *cost.CallEstimate {
	return nil
}

// eval runs the program on the call's variables. Any error (a missing
// field, a type mismatch, the cost limit) and any non-boolean result is
// Unevaluable.
func (p *celProgram) eval(ce *callEval) Outcome {
	if p == nil || ce == nil {
		return Unevaluable
	}
	vars, ok := ce.celVars()
	if !ok {
		return Unevaluable
	}
	out, _, err := p.prg.Eval(vars)
	if err != nil || out == nil {
		return Unevaluable
	}
	b, isBool := out.(types.Bool)
	if !isBool {
		return Unevaluable
	}
	return boolOutcome(bool(b))
}

// celArgs converts decoded JSON arguments into values the CEL type adapter
// takes. The budget was charged before (argEval.chargeWhole). The type
// follows the value, not the decoder: a whole number is a CEL int (so
// `args.n + 1` works and division by zero is an error, not infinity), any
// other number a double, for float64 and json.Number alike. A number that
// is not exactly what its decimal spelling names (`500.00000000000001`, a
// float64 integer at or past 2^53, `1e999`) is an error value: unevaluable
// if the expression reads it, never silently rounded.
func celArgs(v any) (any, error) {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, el := range x {
			c, err := celArgs(el)
			if err != nil {
				return nil, err
			}
			out[k] = c
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, el := range x {
			c, err := celArgs(el)
			if err != nil {
				return nil, err
			}
			out[i] = c
		}
		return out, nil
	case nil, bool, string:
		return x, nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return types.NewErr("number out of range"), nil
		}
		if x == math.Trunc(x) {
			if math.Abs(x) >= maxExactInteger {
				// The plain decoder may already have rounded it.
				return types.NewErr("integer too large to read exactly"), nil
			}
			return int64(x), nil
		}
		return x, nil
	}
	r, ok := exactNumber(v)
	if !ok {
		return types.NewErr("number cannot be read exactly"), nil
	}
	if r.IsInt() {
		if !r.Num().IsInt64() {
			return types.NewErr("integer out of range"), nil
		}
		return r.Num().Int64(), nil
	}
	f, _ := r.Float64()
	if math.IsInf(f, 0) || ratOfFloat(f).Cmp(r) != 0 {
		return types.NewErr("number is not exactly a double"), nil
	}
	return f, nil
}
