// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package engine

import (
	"bufio"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// licensed is the modules whose licence texts the app carries: the first line of each text in
// the folders, "<module path> <version>" (Go itself names no module and is always there).
func licensed(t *testing.T, folders ...string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, folder := range folders {
		entries, err := os.ReadDir(folder)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			f, err := os.Open(filepath.Join(folder, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			line, _ := bufio.NewReader(f).ReadString('\n')
			_ = f.Close()
			if path, _, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
				out[path] = true
			}
		}
	}
	return out
}

// linkedModules are the modules (other than the main one) linked into the packages as built for
// goos (on arm64): what that binary is made of.
func linkedModules(t *testing.T, dir, goos string, packages ...string) []string {
	t.Helper()
	args := append([]string{"list", "-deps", "-f", "{{if .Module}}{{if not .Module.Main}}{{.Module.Path}}{{end}}{{end}}"}, packages...)
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH=arm64", "CGO_ENABLED=1")
	listed, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	seen := map[string]bool{}
	var out []string
	for _, m := range strings.Fields(string(listed)) {
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

// TestEveryLinkedModuleHasItsLicence: the app shows the licence text of every library linked into
// the phone's binary and into the Mac's daemon and command (Sources/OutwrightUI/Resources/Licenses,
// Settings' Licences); a module the engine starts to link fails here until its text is there.
func TestEveryLinkedModuleHasItsLicence(t *testing.T) {
	folder := filepath.Join("..", "Sources", "OutwrightUI", "Resources", "Licenses")
	if _, err := os.Stat(folder); errors.Is(err, fs.ErrNotExist) {
		t.Skip("the app is not here")
	}
	texts := licensed(t, folder)
	for _, step := range []struct {
		name, goos string
		packages   []string
	}{
		{"the phone's binary", "ios", []string{"./mobile/app"}},
		{"the Mac's daemon and command", "darwin", []string{"./cmd/outwrightd", "./cmd/outwright"}},
	} {
		if !t.Run(step.name, func(t *testing.T) {
			for _, m := range linkedModules(t, ".", step.goos, step.packages...) {
				if !texts[m] {
					t.Errorf("%s links %s, and the app carries no licence text for it", step.name, m)
				}
			}
		}) {
			return
		}
	}
}
