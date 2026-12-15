package policy

import (
	"errors"
	"fmt"
	"math"
	"sync"

	"cel.dev/cel-go/cel"
	celast "cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/cost"
	"cel.dev/cel-go/common/operators"
	"cel.dev/cel-go/common/types"
	celref "cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/interpreter"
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

// finiteArithmetic makes a non-finite double from `+ - * /` an error
// (unevaluable) instead of a value: `args.x / 0.0` is infinity in CEL, which
// would satisfy `> 0.0`, while integer division by zero already errors.
func finiteArithmetic(i interpreter.InterpretableV2) (interpreter.InterpretableV2, error) {
	call, ok := i.(interpreter.InterpretableCall)
	if !ok {
		return i, nil
	}
	switch call.Function() {
	case operators.Add, operators.Subtract, operators.Multiply, operators.Divide:
		return finiteCall{call}, nil
	}
	return i, nil
}

type finiteCall struct{ interpreter.InterpretableCall }

func finite(v celref.Val) celref.Val {
	switch x := v.(type) {
	case types.Double:
		if math.IsInf(float64(x), 0) || math.IsNaN(float64(x)) {
			return types.NewErr("arithmetic result is not a finite number")
		}
	case types.Int:
		// Past 2^53 a comparison with a double rounds the integer.
		if x >= maxExactInteger || x <= -maxExactInteger {
			return types.NewErr("arithmetic result is too large to compare exactly")
		}
	case types.Uint:
		if x >= maxExactInteger {
			return types.NewErr("arithmetic result is too large to compare exactly")
		}
	}
	return v
}

func (c finiteCall) Eval(a interpreter.Activation) celref.Val {
	return finite(c.InterpretableCall.Eval(a))
}

func (c finiteCall) Exec(f *interpreter.ExecutionFrame) celref.Val {
	return finite(c.InterpretableCall.Exec(f))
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
	if err := numericSafe(ast); err != nil {
		return nil, err
	}
	est, err := env.EstimateCost(ast, celSizeEstimator{})
	if err != nil {
		return nil, fmt.Errorf("cost estimate: %w", err)
	}
	if est.Min > celCostLimit {
		return nil, fmt.Errorf("the condition costs at least %d to evaluate; the limit is %d", est.Min, celCostLimit)
	}
	prg, err := env.Program(ast, cel.CostLimit(celCostLimit), cel.EvalOptions(cel.OptOptimize), cel.CustomDecoratorV2(finiteArithmetic))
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

// numericSafe refuses double literals at or past 2^53: an int argument is
// converted to double to compare with one, so 2^53 + 1 would equal
// 9007199254740992.0. (A non-finite arithmetic result is an error at
// run time: see finiteArithmetic.)
func numericSafe(a *cel.Ast) error {
	var bad error
	celast.PreOrderVisit(a.NativeRep().Expr(), celast.NewExprVisitor(func(e celast.Expr) {
		if bad != nil || e.Kind() != celast.LiteralKind {
			return
		}
		switch v := e.AsLiteral().(type) {
		case types.Double:
			if !operandNumberExact(float64(v)) {
				bad = fmt.Errorf("number %v is too large to compare exactly (at most 2^53 in magnitude)", float64(v))
			}
		case types.Int:
			if v >= maxExactInteger || v <= -maxExactInteger {
				bad = fmt.Errorf("number %d is too large to compare exactly (at most 2^53 in magnitude)", int64(v))
			}
		case types.Uint:
			if v >= maxExactInteger {
				bad = fmt.Errorf("number %d is too large to compare exactly (at most 2^53 in magnitude)", uint64(v))
			}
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
			return nil, errors.New("number out of range")
		}
		if x == math.Trunc(x) {
			if math.Abs(x) >= maxExactInteger {
				// The plain decoder may already have rounded it.
				return nil, errors.New("integer too large to read exactly")
			}
			return int64(x), nil
		}
		return x, nil
	}
	r, ok := exactNumber(v)
	if !ok {
		return nil, errors.New("number cannot be read exactly")
	}
	if r.IsInt() {
		// Past 2^53 CEL may compare the integer with a (computed) double,
		// rounding it: such numbers are not evaluated (send ids as strings).
		if !r.Num().IsInt64() || r.Num().Int64() >= maxExactInteger || r.Num().Int64() <= -maxExactInteger {
			return nil, errors.New("integer too large to read exactly")
		}
		return r.Num().Int64(), nil
	}
	f, _ := r.Float64()
	if math.IsInf(f, 0) || ratOfFloat(f).Cmp(r) != 0 {
		return nil, errors.New("number is not exactly a double")
	}
	return f, nil
}
