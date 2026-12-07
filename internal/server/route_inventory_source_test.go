package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// Spec 145 FR-008 (1): every pattern of the main router is registered through
// the route inventory, so the remote route walk sees it. This source guard
// fails when a non-test file of this package registers a handler any other
// way: a Handle/HandleFunc call on a receiver other than the inventory, the
// registrar parameter of the two helpers that take one, or a nested mux that
// is itself mounted through the inventory; http.Handle / http.HandleFunc on
// the default mux; or a new http.NewServeMux outside the allowed sites.
//
// (Whatever a new route is, the remote router stays a separate allow-list, so
// a route that slipped past this guard would still answer 404 to a remote
// request; the guard keeps the walk honest.)
func TestRouteInventory_SourceGuard(t *testing.T) {
	// receiver name -> functions in which a Handle/HandleFunc call on it is allowed.
	allowedReceivers := map[string]map[string]bool{
		"routes":   {"startCustomHTTPServer": true},
		"mux":      {"registerHTTPHandlers": true, "registerOAuthLoginRoutes": true},
		"ri":       {"Handle": true, "HandleFunc": true},
		"ri.mux":   {"Handle": true},
		"pprofMux": {"startCustomHTTPServer": true}, // nested, mounted at /debug/pprof/ through the inventory
	}
	// functions allowed to call http.NewServeMux.
	allowedNewMux := map[string]int{"startCustomHTTPServer": 2} // main mux + pprofMux

	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	newMux := map[string]int{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				recv := exprString(sel.X)
				switch sel.Sel.Name {
				case "Handle", "HandleFunc":
					if recv == "http" {
						t.Errorf("%s: %s registers on http.DefaultServeMux", fset.Position(call.Pos()), fn.Name.Name)
						return true
					}
					if len(call.Args) != 2 {
						return true // not a mux registration shape
					}
					if !allowedReceivers[recv][fn.Name.Name] {
						t.Errorf("%s: %s registers a route on %q outside the route inventory (Spec 145 FR-008)",
							fset.Position(call.Pos()), fn.Name.Name, recv)
					}
				case "NewServeMux":
					if recv == "http" {
						newMux[fn.Name.Name]++
					}
				}
				return true
			})
		}
	}
	for fn, n := range newMux {
		if n > allowedNewMux[fn] {
			t.Errorf("%s creates %d ServeMux values (allowed %d): register main-router routes through the route inventory", fn, n, allowedNewMux[fn])
		}
	}
}

func exprString(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return exprString(x.X) + "." + x.Sel.Name
	}
	return "?"
}
