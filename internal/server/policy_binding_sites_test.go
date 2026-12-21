package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// Spec 149 T028/T044: every place a credential's AuthContext is built from
// its stored record (AgentToken.AuthContext()) passes it through the policy
// binding step, so the pin and mode in force come from the policy document,
// never from a stored record that disagrees with it. A new site fails here
// until it is wrapped.
func TestPolicyBinding_EveryCredentialAuthContextSiteIsBound(t *testing.T) {
	wrappers := map[string]bool{"ApplyPolicyBinding": true, "policyBind": true, "bindCallerToPin": true,
		// AccessEvaluator.policyBinding is policyBind, or a candidate policy's
		// binding (runtime.CandidateView.Bind); set only by newAccessEvaluatorIn.
		"policyBinding": true}
	for _, dir := range []string{".", filepath.Join("..", "httpapi")} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, f, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			var stack []ast.Node
			ast.Inspect(file, func(n ast.Node) bool {
				if n == nil {
					stack = stack[:len(stack)-1]
					return true
				}
				stack = append(stack, n)
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) != 0 {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "AuthContext" {
					return true
				}
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "auth" {
					return true
				}
				bound := false
				if len(stack) >= 2 {
					if parent, ok := stack[len(stack)-2].(*ast.CallExpr); ok {
						switch fn := parent.Fun.(type) {
						case *ast.SelectorExpr:
							bound = wrappers[fn.Sel.Name]
						case *ast.Ident:
							bound = wrappers[fn.Name]
						}
					}
				}
				if !bound {
					t.Errorf("%s: a credential AuthContext is built without the policy binding step (wrap it in ApplyPolicyBinding)",
						fset.Position(call.Pos()))
				}
				return true
			})
		}
	}
}
