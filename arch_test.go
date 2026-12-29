// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
)

const modulePath = "github.com/outwright/outwright-engine"

// allowed is the daemon's architecture as an import table: a package kind and the kinds it may
// import. A kind is the package's first directory under the module. cmd/… may import anything,
// and so may compose/, the compositions' shared code.
var allowed = map[string][]string{
	"transport": {"commands", "model", "protocol", "platform"},
	"commands":  {"commands", "services", "model", "protocol"},
	"services":  {"services", "store", "adapters", "model", "platform"},
	"store":     {"model"},
	"adapters":  {"adapters", "model"},
	"mobile":    {"mobile", "compose", "platform", "model"},
	"fakes":     {"fakes", "adapters", "model"},
	"model":     {},
	"protocol":  {},
	"platform":  {"platform", "model"},
	"client":    {"protocol", "client"},
}

// goFile is one Go file of the module, with the kind of the package it is in.
type goFile struct {
	path, kind string
	imports    []string
	cgo        bool
}

func moduleFiles(t *testing.T) []goFile {
	t.Helper()
	var files []goFile
	fset := token.NewFileSet()
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" || d.Name() == "bin") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		gf := goFile{path: filepath.ToSlash(path)}
		if dir := filepath.ToSlash(filepath.Dir(path)); dir != "." {
			gf.kind = strings.SplitN(dir, "/", 2)[0]
		}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			if p == "C" {
				gf.cgo = true
			}
			gf.imports = append(gf.imports, p)
		}
		files = append(files, gf)
		return nil
	})
	if err != nil {
		t.Fatalf("walking the module: %v", err)
	}
	return files
}

// importsFollowTheLayers holds the table in architecture.md: nothing imports upward.
func importsFollowTheLayers(t *testing.T, files []goFile) {
	kinds := 0
	for _, f := range files {
		// mobile/check imports every package to build them for iOS; anything else in mobile (the
		// phone's binding, L84) is held by the table like any package.
		if f.kind == "" || f.kind == "cmd" || f.kind == "compose" || strings.HasPrefix(f.path, "mobile/check/") {
			continue
		}
		kinds++
		may, known := allowed[f.kind]
		if !known {
			t.Errorf("%s: package kind %q is not in the layering table", f.path, f.kind)
			continue
		}
		for _, imp := range f.imports {
			rest, ours := strings.CutPrefix(imp, modulePath+"/")
			if !ours {
				continue
			}
			target := strings.SplitN(rest, "/", 2)[0]
			if target == "fakes" && strings.HasSuffix(f.path, "_test.go") {
				continue // tests reach the fake servers; TestNothingInTheProductImportsFakes holds the rest
			}
			if target == "compose" && f.kind == "client" && strings.HasSuffix(f.path, "_test.go") {
				continue // a client's end-to-end test runs a daemon, composed as cmd/ composes one
			}
			if (target == "compose" || target == "protocol") && f.kind == "protocol" && strings.HasSuffix(f.path, "_test.go") {
				continue // the protocol document's test reads the catalog of a composed daemon
			}
			if !slices.Contains(may, target) {
				t.Errorf("%s imports %s: %s may not import %s", f.path, imp, f.kind, target)
			}
		}
	}
	if kinds == 0 {
		t.Fatal("no layered packages found")
	}
}

// iosExcluded are the packages the phone never links: the binaries, the terminal client, the Mac's
// platform, the fakes and test support (the generated store among them), and the check itself.
var iosExcluded = []string{"cmd/", "client/cli", "platform/darwin", "fakes/", "mobile/check", "mobile/app",
	"compose/composetest", "compose/storegen", "model/internal/genzones", "services/accounts/accountstest", "services/mail/mailtest"}

// everyPackageIsCheckedForIOS keeps mobile/check complete: every package the phone may link is
// imported there, so make engine-ios binds it for iOS, and a new one can't be forgotten.
func everyPackageIsCheckedForIOS(t *testing.T, files []goFile) {
	packages, imported := map[string]bool{}, map[string]bool{}
	for _, f := range files {
		dir := filepath.ToSlash(filepath.Dir(f.path))
		if !strings.HasSuffix(f.path, "_test.go") && dir != "." {
			packages[dir] = true
		}
		if dir == "mobile/check" {
			for _, imp := range f.imports {
				if rest, ours := strings.CutPrefix(imp, modulePath+"/"); ours {
					imported[rest] = true
				}
			}
		}
	}
	for pkg := range packages {
		excluded := slices.ContainsFunc(iosExcluded, func(e string) bool {
			return pkg == strings.TrimSuffix(e, "/") || strings.HasPrefix(pkg, e) && strings.HasSuffix(e, "/")
		})
		if !excluded && !imported[pkg] {
			t.Errorf("%s is neither imported by mobile/check nor excluded from it", pkg)
		}
	}
}

// noCGoOutsideDarwin keeps CGo in platform/darwin, so every other package builds for
// Windows and Linux.
func noCGoOutsideDarwin(t *testing.T, files []goFile) {
	for _, f := range files {
		if f.cgo && !strings.HasPrefix(f.path, "platform/darwin/") {
			t.Errorf("%s uses CGo outside platform/darwin", f.path)
		}
	}
}

// testSupport are the packages of test support outside the fakes, which no product package
// imports: they may import the fakes as tests do.
var testSupport = []string{"compose/composetest", "services/accounts/accountstest", "services/mail/mailtest"}

// nothingInTheProductImportsFakes keeps the fakes test support: only tests, test support and
// the fakes themselves may import them.
func nothingInTheProductImportsFakes(t *testing.T, files []goFile) {
	for _, f := range files {
		if strings.HasSuffix(f.path, "_test.go") || f.kind == "fakes" ||
			slices.Contains(testSupport, filepath.ToSlash(filepath.Dir(f.path))) {
			continue
		}
		for _, imp := range f.imports {
			if imp == modulePath+"/fakes" || strings.HasPrefix(imp, modulePath+"/fakes/") {
				t.Errorf("%s imports the fakes", f.path)
			}
			if p, ok := strings.CutPrefix(imp, modulePath+"/"); ok && slices.Contains(testSupport, p) {
				t.Errorf("%s imports the test support %s", f.path, p)
			}
		}
	}
}

// clockAllowed are the sites the clock lint lets through, as "path: call": calls whose names say
// Throttle but are no delay.
var clockAllowed = []string{
	// graphserver's ThrottleBatch makes the fake answer 429 with Retry-After: an answer, no delay.
	"adapters/graph/graph_test.go: .ThrottleBatch",
	// The write timeout runs on the fake socket's own clock, which the test moves: no wall clock.
	"adapters/lineconn/conn_test.go: Timeout",
}

// testsLeaveTheClockToTheWaits keeps every test's order on gates and waits: no test code
// outside fakes/wait sleeps, sets a short deadline, times itself or slows a fake.
func testsLeaveTheClockToTheWaits(t *testing.T, files []goFile) {
	found, err := wait.ClockCalls(".", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range found {
		path, rest, _ := strings.Cut(f, ":")
		_, call, _ := strings.Cut(rest, ": ")
		if !slices.Contains(clockAllowed, path+": "+call) {
			t.Errorf("%s: a test takes its order from a gate or a wait (fakes/wait), never from the clock", f)
		}
	}
}

// rootsAllowed are the functions that start a context from context.Background() which the
// engine's lifecycle ends, as "<file>:<func>".
var rootsAllowed = map[string]bool{
	// The daemon's and the command's process roots: a signal (SIGINT, SIGTERM) ends them.
	"compose/daemon.go:Daemon": true,
	"client/cli/cli.go:main":   true,
	// Each wait of Close is given closeGrace or cancelGrace (Close has no caller's context).
	"compose/engine.go:Close": true,
	// The store's upkeep: haltUpkeep cancels it.
	"compose/engine.go:startUpkeep": true,
	// A job's root: cancelJob cancels it.
	"transport/jobs.go:startJob": true,
	// The phone engine's root: Close cancels it.
	"mobile/app/app.go:start": true,
	// Behind's root: Halt cancels it, and work handed to Go ends with it.
	"model/behind.go:Go":                   true,
	"services/accounts/attention.go:start": true,
	// The reminder plans' root: PauseReminders cancels it.
	"services/davsync/replan.go:newReplans":      true,
	"services/davsync/replan.go:ResumeReminders": true,
	// The coordinator's root: Stop cancels it.
	"services/mail/coordinator.go:NewCoordinator": true,
	// A JMAP event source's reader: stopWatch cancels it when the syncer retires.
	"services/mail/jmapsync.go:watch": true,
	// The push service's root: Close cancels it.
	"services/push/controller.go:New": true,
	// The store's open runs before the engine exists to cancel it, and a migration is never cut
	// short: a half-migrated database is rolled back and tried again at the next open.
	"store/store.go:openWith":     true,
	"store/migrations.go:migrate": true,
}

// noUnboundedContextOnTheUsersPath keeps every context.Background() in product code bounded
// by a timeout or ended by the engine's lifecycle: one that nothing ends can hang the user's path.
func noUnboundedContextOnTheUsersPath(t *testing.T, files []goFile) {
	found, err := wait.UnboundedRoots(".", rootsAllowed)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range found {
		t.Errorf("%s: a context is bounded by a timeout or rooted in the engine's lifecycle, never context.Background()", f)
	}
}

// testSeamsAreCalledOnlyFromTests keeps the store's test-only seams out of product code: a
// call of one in a file that is not a _test.go file is refused.
func testSeamsAreCalledOnlyFromTests(t *testing.T, files []goFile) {
	seams := []string{"HoldReadsForTest"}
	for _, f := range files {
		if strings.HasSuffix(f.path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), f.path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && slices.Contains(seams, sel.Sel.Name) {
				t.Errorf("%s calls %s: a test seam is called from a _test.go file only", f.path, sel.Sel.Name)
			}
			return true
		})
	}
}

// TestTheModuleKeepsItsRules is the engine's rules, checked on one parse of the module: the
// layers, the iOS check, where CGo lives, the fakes, the clock, unbounded contexts and test seams.
func TestTheModuleKeepsItsRules(t *testing.T) {
	files := moduleFiles(t)
	for _, step := range []struct {
		name  string
		check func(*testing.T, []goFile)
	}{
		{"imports follow the layers", importsFollowTheLayers},
		{"every package is checked for iOS", everyPackageIsCheckedForIOS},
		{"cgo only on Darwin", noCGoOutsideDarwin},
		{"the product never imports a fake", nothingInTheProductImportsFakes},
		{"tests leave the clock to the waits", testsLeaveTheClockToTheWaits},
		{"no unbounded context on the user's path", noUnboundedContextOnTheUsersPath},
		{"test seams are called only from tests", testSeamsAreCalledOnlyFromTests},
	} {
		if !t.Run(step.name, func(t *testing.T) { step.check(t, files) }) {
			return
		}
	}
}
