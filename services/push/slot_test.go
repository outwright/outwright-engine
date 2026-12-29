// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"os"
	"slices"
	"strings"
	"testing"
)

// The owner's push calls answer at once: from SetDeviceToken, Want, AccountChanged and
// MailboxChanged no path through this package's calls reaches push's slot (acquire, or the turn
// itself), but inside the work they hand to Behind.Go (or later, the service's door to it).
// ownersCallsNeverTakeTheSlot reads the package and fails for an owner's call that waits for push's slot.
func ownersCallsNeverTakeTheSlot(t *testing.T) {
	t.Helper()
	bodies := packageBodies(t)
	var reaching []string
	for _, entry := range []string{"SetDeviceToken", "Want", "AccountChanged", "MailboxChanged"} {
		if _, ok := bodies[entry]; !ok {
			t.Fatalf("no %s in the package", entry)
		}
		if takesTheSlot(bodies, entry, map[string]*bool{}) {
			reaching = append(reaching, entry)
		}
	}
	if len(reaching) > 0 {
		t.Fatalf("these take push's slot before they answer: %v", reaching)
	}
}

// packageBodies is every function's and method's body in the package's product files, by name
// (methods of every type under the one name: a call by that name may reach any of them).
func packageBodies(t *testing.T) map[string][]*ast.BlockStmt {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := gotoken.NewFileSet()
	bodies := map[string][]*ast.BlockStmt{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
				bodies[fn.Name.Name] = append(bodies[fn.Name.Name], fn.Body)
			}
		}
	}
	return bodies
}

// handsBehind is whether a call hands its function arguments to run behind the answer.
func handsBehind(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && (sel.Sel.Name == "Go" && strings.HasSuffix(exprText(sel.X), "Behind") || sel.Sel.Name == "later")
}

// exprText is a selector chain's text (s.cfg.Behind), "" for anything else.
func exprText(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return exprText(e.X) + "." + e.Sel.Name
	}
	return ""
}

// takesTheSlot is whether name's bodies reach the slot, outside work handed behind. seen holds
// each name's answer once known, nil while it is being looked at (a call back into it adds
// nothing).
func takesTheSlot(bodies map[string][]*ast.BlockStmt, name string, seen map[string]*bool) bool {
	if known, ok := seen[name]; ok {
		return known != nil && *known
	}
	seen[name] = nil
	found := false
	defer func() { seen[name] = &found }()
	for _, body := range bodies[name] {
		ast.Inspect(body, func(n ast.Node) bool {
			if found {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if handsBehind(call) {
				// What the call is given is looked at, but for the work it is handed.
				for _, arg := range call.Args {
					if _, lit := arg.(*ast.FuncLit); !lit {
						ast.Inspect(arg, func(m ast.Node) bool {
							if c, ok := m.(*ast.CallExpr); ok && reaches(bodies, c, seen) {
								found = true
							}
							return !found
						})
					}
				}
				return false
			}
			if reaches(bodies, call, seen) {
				found = true
				return false
			}
			return true
		})
	}
	return found
}

// reaches is whether the call is the slot's own, or one into a body that takes it.
func reaches(bodies map[string][]*ast.BlockStmt, call *ast.CallExpr, seen map[string]*bool) bool {
	var callee string
	switch f := call.Fun.(type) {
	case *ast.Ident:
		callee = f.Name
	case *ast.SelectorExpr:
		callee = f.Sel.Name
		if strings.HasSuffix(exprText(f.X), ".op") {
			return true
		}
	default:
		return false
	}
	if slices.Contains([]string{"acquire", "acquireFirst"}, callee) {
		return true
	}
	if _, ok := bodies[callee]; !ok {
		return false
	}
	return takesTheSlot(bodies, callee, seen)
}
