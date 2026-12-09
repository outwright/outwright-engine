// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
)

// signedApp finds an installed app signed one way (from the Mac App Store, or with a Developer
// ID) and answers its path and team.
func signedApp(t *testing.T, fromStore bool) (string, string) {
	t.Helper()
	apps, _ := filepath.Glob("/Applications/*.app")
	team := regexp.MustCompile(`(?m)^TeamIdentifier=([A-Z0-9]{10})$`)
	for _, app := range apps {
		_, err := os.Stat(filepath.Join(app, "Contents", "_MASReceipt"))
		if (err == nil) != fromStore {
			continue
		}
		out, _ := exec.Command("codesign", "-dvv", app).CombinedOutput()
		if !fromStore && !regexp.MustCompile(`Authority=Developer ID Application`).Match(out) {
			continue
		}
		if m := team.FindSubmatch(out); m != nil {
			return app, string(m[1])
		}
	}
	t.Skip("no such app installed to check the requirement against")
	return "", ""
}

func satisfies(app, req string) bool {
	return exec.Command("codesign", "-v", "-R="+req, app).Run() == nil
}

// The requirement must hold for the apps a release ships: one Apple signs for the Mac App Store
// (whose leaf certificate is Apple's, not the team's) and one signed with a Developer ID.
func TestRequirementHoldsForAStoreSignedApp(t *testing.T) {
	app, team := signedApp(t, true)
	if !satisfies(app, requirement(team)) {
		t.Fatalf("%s, team %s, does not meet %s", app, team, requirement(team))
	}
	if satisfies(app, requirement("ZZZZZZZZZZ")) {
		t.Fatal("another team's requirement passed")
	}
}

func TestRequirementHoldsForADeveloperIDApp(t *testing.T) {
	app, team := signedApp(t, false)
	if !satisfies(app, requirement(team)) {
		t.Fatalf("%s, team %s, does not meet %s", app, team, requirement(team))
	}
	if satisfies(app, requirement("ZZZZZZZZZZ")) {
		t.Fatal("another team's requirement passed")
	}
}

func TestOurAppIsKnownByItsSignedIdentifier(t *testing.T) {
	server, _ := unixPair(t)
	id, ok := peerIdentifier(server, "always")
	if !ok || id == "" {
		t.Fatal("the peer's signed identifier was not read")
	}
	if (&Peers{requirement: "always"}).IsOurApp(server) {
		t.Fatalf("a peer signed as %q passed as Outwright's app", id)
	}
}
