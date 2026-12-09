// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package engine

import (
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

// TestImportsFollowTheLayers holds the table in architecture.md: nothing imports upward.
func TestImportsFollowTheLayers(t *testing.T) {
	files := moduleFiles(t)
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

// TestEveryPackageIsCheckedForIOS keeps mobile/check complete: every package the phone may link is
// imported there, so make engine-ios binds it for iOS, and a new one can't be forgotten.
func TestEveryPackageIsCheckedForIOS(t *testing.T) {
	files := moduleFiles(t)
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

// TestNoCGoOutsideDarwin keeps CGo in platform/darwin, so every other package builds for
// Windows and Linux.
func TestNoCGoOutsideDarwin(t *testing.T) {
	for _, f := range moduleFiles(t) {
		if f.cgo && !strings.HasPrefix(f.path, "platform/darwin/") {
			t.Errorf("%s uses CGo outside platform/darwin", f.path)
		}
	}
}

// testSupport are the packages of test support outside the fakes, which no product package
// imports: they may import the fakes as tests do.
var testSupport = []string{"compose/composetest", "services/accounts/accountstest", "services/mail/mailtest"}

// TestNothingInTheProductImportsFakes keeps the fakes test support: only tests, test support and
// the fakes themselves may import them.
func TestNothingInTheProductImportsFakes(t *testing.T) {
	for _, f := range moduleFiles(t) {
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
	"adapters/graph/mail_test.go: .ThrottleBatch",
	// The broker's own Throttle method is the product behaviour under test.
	"services/mail/broker_test.go: .Throttle",
	// The write timeout runs on the fake socket's own clock, which the test moves: no wall clock.
	"adapters/lineconn/conn_test.go: Timeout",
}

// TestTestsLeaveTheClockToTheWaits keeps every test's order on gates and waits: no test code
// outside fakes/wait sleeps, sets a short deadline, times itself or slows a fake.
func TestTestsLeaveTheClockToTheWaits(t *testing.T) {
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
