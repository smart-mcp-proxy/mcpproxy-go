package policy

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const modulePath = "github.com/smart-mcp-proxy/mcpproxy-go"

// forbiddenImports are the stateful packages internal/policy must never
// depend on, directly or transitively (plan.md "Structure Decision").
var forbiddenImports = []string{
	modulePath + "/internal/server",
	modulePath + "/internal/runtime",
	modulePath + "/internal/httpapi",
}

// TestPolicyPackageImportGuard walks the module-internal import graph of
// internal/policy (non-test files) and fails when any forbidden package, or
// a sub-package of one, is reached.
func TestPolicyPackageImportGuard(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	var walk func(pkg string, chain []string)
	walk = func(pkg string, chain []string) {
		if seen[pkg] {
			return
		}
		seen[pkg] = true
		for _, f := range forbiddenImports {
			if pkg == f || strings.HasPrefix(pkg, f+"/") {
				t.Errorf("internal/policy must not import %s (import chain: %s)", pkg, strings.Join(append(chain, pkg), " -> "))
				return
			}
		}
		for _, imp := range directImports(t, filepath.Join(root, strings.TrimPrefix(pkg, modulePath+"/"))) {
			if strings.HasPrefix(imp, modulePath+"/") {
				walk(imp, append(chain, pkg))
			}
		}
	}
	walk(modulePath+"/internal/policy", nil)
}

// TestImportGuardCatchesForbidden pins that the guard's matcher fires on a
// forbidden path (so a broken walk cannot pass vacuously).
func TestImportGuardCatchesForbidden(t *testing.T) {
	imps := directImports(t, ".")
	if len(imps) == 0 {
		t.Fatal("directImports found no imports in internal/policy: the guard walk would pass vacuously")
	}
	hit := false
	for _, f := range forbiddenImports {
		if strings.HasPrefix(modulePath+"/internal/runtime/x", f+"/") {
			hit = true
		}
	}
	if !hit {
		t.Fatal("forbidden prefix match broken")
	}
}

// directImports returns the imports of the non-test Go files of dir.
func directImports(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	set := map[string]bool{}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			set[p] = true
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	return out
}
