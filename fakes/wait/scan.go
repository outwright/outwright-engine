// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package wait

import (
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// clockFuncs are the calls that hand a test's order to the clock, by import path and name.
var clockFuncs = map[string][]string{
	"time":    {"Sleep", "After", "NewTimer", "NewTicker", "Tick", "AfterFunc", "Since", "Until"},
	"context": {"WithTimeout"},
}

// watched are the imports the lint reads a file's names of.
var watched = []string{"time", "context"}

// units are the time package's durations, for reading a constant duration.
var units = map[string]time.Duration{
	"Nanosecond": time.Nanosecond, "Microsecond": time.Microsecond, "Millisecond": time.Millisecond,
	"Second": time.Second, "Minute": time.Minute, "Hour": time.Hour,
}

// offTags are the build tags of the runs that are no unit tests: the perf, e2e and fuzz files
// measure time or wait on real servers by design.
var offTags = []string{"perf", "e2e", "fuzz"}

// ClockCalls lists every place under root where test code takes its order from the clock: a call
// of time.Sleep, time.After, time.NewTimer, time.NewTicker, time.Tick, time.AfterFunc,
// context.WithTimeout, time.Since or time.Until, a time.Now().Sub(…), a deadline time.Now().Add(d)
// with d a constant under a minute (however it is used: context.WithDeadline, a product's
// deadline, a socket's), such a constant given to a field or variable named …Wait, …Delay,
// …Interval, …Timeout, …Within, …Life, …Poll or …Handshake (or the word alone in lower case: in a
// composite literal, an assignment or a declaration, but for a want… or expected… value a test
// compares against), a method named Delay… or Throttle…, and a field AcceptDelay, each as
// "path:line: call" with path relative to root. A deadline or timeout from the wait limit, one
// already past (time.Now(), a timeout of a nanosecond) and one in the past (a negative d) pass. Test
// code is every _test.go file and the non-test files of the test-support packages (a directory
// named …test, such as composetest). fakes/wait itself, testdata, the perf, e2e and fuzz files, and
// whatever skip returns true for (a path relative to root, of a directory or a file) are left out.
// The files are parsed, so a comment or a string never matches.
func ClockCalls(root string, skip func(rel string) bool) ([]string, error) {
	var found []string
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "." {
				return nil
			}
			if strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" || rel == "fakes/wait" ||
				strings.HasSuffix(rel, "/fakes/wait") || (skip != nil && skip(rel)) {
				return filepath.SkipDir
			}
			return nil
		}
		if !isTestCode(rel) || strings.HasSuffix(rel, "_fuzz_test.go") || (skip != nil && skip(rel)) {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return err
		}
		if offRun(f) {
			return nil
		}
		for _, c := range clockCallsIn(f) {
			found = append(found, fmt.Sprintf("%s:%d: %s", rel, fset.Position(c.pos).Line, c.call))
		}
		return nil
	})
	return found, err
}

// isTestCode reports whether the Go file at rel is test code: a _test.go file, or a file of a
// test-support package (its directory's name ends in "test").
func isTestCode(rel string) bool {
	if !strings.HasSuffix(rel, ".go") {
		return false
	}
	if strings.HasSuffix(rel, "_test.go") {
		return true
	}
	dir := filepath.Base(filepath.Dir(filepath.FromSlash(rel)))
	return dir != "." && strings.HasSuffix(dir, "test")
}

// offRun reports whether f is built only for a perf, e2e or fuzz run.
func offRun(f *ast.File) bool {
	for _, group := range f.Comments {
		if group.Pos() >= f.Package {
			break
		}
		for _, c := range group.List {
			if !constraint.IsGoBuild(c.Text) {
				continue
			}
			expr, err := constraint.Parse(c.Text)
			if err != nil {
				continue
			}
			mentions := false
			expr.Eval(func(tag string) bool {
				mentions = mentions || slices.Contains(offTags, tag)
				return true
			})
			if mentions && !expr.Eval(func(tag string) bool { return !slices.Contains(offTags, tag) }) {
				return true
			}
		}
	}
	return false
}

type clockCall struct {
	pos  token.Pos
	call string
}

func clockCallsIn(f *ast.File) []clockCall {
	// names maps the file's local name of each watched package to its import path.
	names := map[string]string{}
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil || !slices.Contains(watched, path) {
			continue
		}
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		names[name] = path
	}
	pkgFunc := func(e ast.Expr) (string, bool) {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok {
			return "", false
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok {
			return "", false
		}
		path, ok := names[id.Name]
		if !ok {
			return "", false
		}
		return path + "." + sel.Sel.Name, true
	}
	// isNow reports whether e is time.Now().
	isNow := func(e ast.Expr) bool {
		call, ok := ast.Unparen(e).(*ast.CallExpr)
		if !ok || len(call.Args) != 0 {
			return false
		}
		name, ok := pkgFunc(call.Fun)
		return ok && name == "time.Now"
	}
	// constant reads e as a constant duration in nanoseconds: literals, the time package's units,
	// time.Duration(…), and the arithmetic between them.
	var constant func(e ast.Expr) (float64, bool)
	constant = func(e ast.Expr) (float64, bool) {
		switch e := ast.Unparen(e).(type) {
		case *ast.BasicLit:
			if e.Kind != token.INT && e.Kind != token.FLOAT {
				return 0, false
			}
			v, err := strconv.ParseFloat(strings.ReplaceAll(e.Value, "_", ""), 64)
			if err != nil {
				n, err := strconv.ParseInt(e.Value, 0, 64)
				return float64(n), err == nil
			}
			return v, true
		case *ast.SelectorExpr:
			name, ok := pkgFunc(e)
			if !ok || !strings.HasPrefix(name, "time.") {
				return 0, false
			}
			unit, ok := units[strings.TrimPrefix(name, "time.")]
			return float64(unit), ok
		case *ast.CallExpr:
			name, ok := pkgFunc(e.Fun)
			if !ok || name != "time.Duration" || len(e.Args) != 1 {
				return 0, false
			}
			return constant(e.Args[0])
		case *ast.UnaryExpr:
			v, ok := constant(e.X)
			switch e.Op {
			case token.SUB:
				return -v, ok
			case token.ADD:
				return v, ok
			}
		case *ast.BinaryExpr:
			x, okX := constant(e.X)
			y, okY := constant(e.Y)
			if !okX || !okY {
				return 0, false
			}
			switch e.Op {
			case token.MUL:
				return x * y, true
			case token.QUO:
				if y == 0 {
					return 0, false
				}
				return x / y, true
			case token.ADD:
				return x + y, true
			case token.SUB:
				return x - y, true
			}
		}
		return 0, false
	}
	// short reports whether e is a constant duration ahead, under the minute a hang guard has; a
	// nanosecond has passed by the time anything waits on it, as time.Now() has.
	short := func(e ast.Expr) bool {
		v, ok := constant(e)
		return ok && v > float64(time.Nanosecond) && v < float64(time.Minute)
	}
	// spans reports whether e is a short constant duration written with a time unit: a count with
	// none (a recurrence's interval) is no wait.
	spans := func(e ast.Expr) bool {
		unit := false
		ast.Inspect(e, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if name, ok := pkgFunc(sel); ok && strings.HasPrefix(name, "time.") {
					unit = true
				}
			}
			return !unit
		})
		return unit && short(e)
	}
	// expectation reports whether one of targets is a variable named want… or expected…: a value
	// a test compares against, which waits for nothing.
	expectation := func(targets ...ast.Expr) bool {
		for _, e := range targets {
			id, ok := e.(*ast.Ident)
			if ok && (strings.HasPrefix(id.Name, "want") || strings.HasPrefix(id.Name, "expected")) {
				return true
			}
		}
		return false
	}
	// timed reports whether name is a field's or a variable's that holds how long something waits.
	timed := func(name string) bool {
		for _, word := range []string{"Wait", "Delay", "Interval", "Timeout", "Within", "Life", "Poll", "Handshake"} {
			if strings.HasSuffix(name, word) || name == strings.ToLower(word) {
				return true
			}
		}
		return false
	}
	var found []clockCall
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if name, ok := pkgFunc(n.Fun); ok {
				pkg, fn, _ := strings.Cut(name, ".")
				if slices.Contains(clockFuncs[pkg], fn) {
					found = append(found, clockCall{n.Pos(), name})
				}
				return true
			}
			sel, ok := n.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if isNow(sel.X) {
				switch {
				case sel.Sel.Name == "Sub":
					found = append(found, clockCall{n.Pos(), "time.Now().Sub"})
				case sel.Sel.Name == "Add" && len(n.Args) == 1 && short(n.Args[0]):
					found = append(found, clockCall{n.Pos(), "time.Now().Add"})
				}
				return true
			}
			if strings.HasPrefix(sel.Sel.Name, "Delay") || strings.HasPrefix(sel.Sel.Name, "Throttle") {
				found = append(found, clockCall{n.Pos(), "." + sel.Sel.Name})
			}
		case *ast.AssignStmt:
			if expectation(n.Lhs...) {
				return false
			}
			if len(n.Lhs) != len(n.Rhs) {
				return true
			}
			for i, l := range n.Lhs {
				var name string
				switch l := l.(type) {
				case *ast.SelectorExpr:
					name = l.Sel.Name
				case *ast.Ident:
					name = l.Name
				}
				// AcceptDelay is reported where it is named, whatever it is given.
				if name != "AcceptDelay" && timed(name) && spans(n.Rhs[i]) {
					found = append(found, clockCall{l.Pos(), name})
				}
			}
		case *ast.ValueSpec:
			names := make([]ast.Expr, len(n.Names))
			for i, id := range n.Names {
				names[i] = id
			}
			if expectation(names...) {
				return false
			}
			if len(n.Names) != len(n.Values) {
				return true
			}
			for i, id := range n.Names {
				if timed(id.Name) && spans(n.Values[i]) {
					found = append(found, clockCall{id.Pos(), id.Name})
				}
			}
		case *ast.KeyValueExpr:
			id, ok := n.Key.(*ast.Ident)
			if !ok {
				return true
			}
			if id.Name == "AcceptDelay" {
				found = append(found, clockCall{n.Pos(), "AcceptDelay"})
				return true
			}
			if timed(id.Name) && spans(n.Value) {
				found = append(found, clockCall{n.Pos(), id.Name})
			}
		case *ast.SelectorExpr:
			if n.Sel.Name == "AcceptDelay" {
				found = append(found, clockCall{n.Pos(), "AcceptDelay"})
			}
		}
		return true
	})
	return found
}

// UnboundedRoots lists every place under dir where product code starts a context from
// context.Background() that is neither the first argument of context.WithTimeout or
// context.WithDeadline nor in a function named in allowed ("<file>:<func>", the file relative to
// dir, the function's name without its receiver), as "path:line: in func". Product code is every
// non-test Go file outside fakes, testdata, the test-support directories (named …test) and cmd/,
// the mains. A root in an allowed function is one the engine's lifecycle ends.
func UnboundedRoots(dir string, allowed map[string]bool) ([]string, error) {
	var found []string
	fset := token.NewFileSet()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" || d.Name() == "fakes" ||
				strings.HasSuffix(d.Name(), "test") || rel == "cmd") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || isTestCode(rel) {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ctxName := ""
		for _, imp := range f.Imports {
			if p, err := strconv.Unquote(imp.Path.Value); err == nil && p == "context" {
				ctxName = "context"
				if imp.Name != nil {
					ctxName = imp.Name.Name
				}
			}
		}
		if ctxName == "" {
			return nil
		}
		isCtx := func(e ast.Expr, names ...string) bool {
			call, ok := e.(*ast.CallExpr)
			if !ok {
				return false
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return false
			}
			id, ok := sel.X.(*ast.Ident)
			return ok && id.Name == ctxName && slices.Contains(names, sel.Sel.Name)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				if gd, isGen := decl.(*ast.GenDecl); isGen {
					for _, c := range unboundedIn(gd, isCtx) {
						found = append(found, fmt.Sprintf("%s:%d: in a package-level declaration", rel, fset.Position(c).Line))
					}
				}
				continue
			}
			if allowed[rel+":"+fn.Name.Name] {
				continue
			}
			for _, c := range unboundedIn(fn, isCtx) {
				found = append(found, fmt.Sprintf("%s:%d: in %s", rel, fset.Position(c).Line, fn.Name.Name))
			}
		}
		return nil
	})
	return found, err
}

// unboundedIn returns the positions of the context.Background() calls under n that are not the
// first argument of a WithTimeout or WithDeadline.
func unboundedIn(n ast.Node, isCtx func(ast.Expr, ...string) bool) []token.Pos {
	bounded := map[ast.Expr]bool{}
	var found []token.Pos
	ast.Inspect(n, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if isCtx(call, "WithTimeout", "WithDeadline") && len(call.Args) > 0 {
			bounded[call.Args[0]] = true
		}
		if isCtx(call, "Background") && !bounded[call] {
			found = append(found, call.Pos())
		}
		return true
	})
	return found
}
