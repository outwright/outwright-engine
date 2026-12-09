// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

// unixPair is both ends of a Unix socket within this test process.
func unixPair(t *testing.T) (server, client net.Conn) {
	t.Helper()
	dir, err := os.MkdirTemp("", "owp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := l.Accept()
		accepted <- c
	}()
	client, err = net.Dial("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	server = <-accepted
	t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
	return server, client
}

func TestTheTestBinaryIsNotOurApp(t *testing.T) {
	server, _ := unixPair(t)
	if NewPeers("ABCDE12345").IsOurApp(server) {
		t.Fatal("an unsigned test binary passed as Outwright's app")
	}
}

func TestPeerCodeIsCheckedAgainstTheRequirement(t *testing.T) {
	// The test binary is ad hoc signed by the linker; "always" passes only once the audit token
	// has led to the peer's code and its signature checked valid.
	server, _ := unixPair(t)
	if !peerSatisfies(server, `always`) {
		t.Fatal("the peer's code was not found from its audit token")
	}
	if peerSatisfies(server, `identifier "app.outwright.mac"`) {
		t.Fatal("a requirement the peer does not meet passed")
	}
}

func TestABadTeamIDVerifiesNobody(t *testing.T) {
	server, _ := unixPair(t)
	for _, team := range []string{"", "abc", `X" or always or "`} {
		if NewPeers(team).IsOurApp(server) {
			t.Fatalf("team %q verified a peer", team)
		}
	}
}

func TestAPipeIsNotOurApp(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if NewPeers("ABCDE12345").IsOurApp(a) {
		t.Fatal("an in-process pipe passed as Outwright's app")
	}
}

func TestRequirementCompiles(t *testing.T) {
	if !requirementCompiles(requirement("ABCDE12345")) {
		t.Fatalf("the requirement does not compile: %s", requirement("ABCDE12345"))
	}
	if !requirementCompiles(storeRequirement) {
		t.Fatalf("the App Store requirement does not compile: %s", storeRequirement)
	}
}

// Only an app a release could have signed is ours: never one with get-task-allow, which a
// debugger could take over, and, when signed with the team's Developer ID, only one with the
// hardened runtime. Apple signs App Store builds itself, and they need not carry the hardened
// runtime.
func TestOnlyAReleaseSignaturePasses(t *testing.T) {
	for _, c := range []struct {
		name         string
		flags        uint32
		getTaskAllow bool
		appStore     bool
		want         bool
	}{
		{"Developer ID, hardened", runtimeFlag, false, false, true},
		{"Developer ID, hardened, other flags", runtimeFlag | 0x2, false, false, true},
		{"Developer ID without the hardened runtime", 0, false, false, false},
		{"Developer ID, other flags only", 0x2, false, false, false},
		{"Developer ID with get-task-allow", runtimeFlag, true, false, false},
		{"Developer ID, neither", 0, true, false, false},
		{"App Store without the hardened runtime", 0, false, true, true},
		{"App Store, hardened", runtimeFlag, false, true, true},
		{"App Store with get-task-allow", 0, true, true, false},
		{"App Store, hardened, with get-task-allow", runtimeFlag, true, true, false},
	} {
		if got := releaseSigned(c.flags, c.getTaskAllow, c.appStore); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// An app's identifier starts app.outwright.; the daemon's own bundle (app.outwright.daemon) and the
// CLI (outwright) are never one of Outwright's apps, so neither may answer a confirm. Only the
// daemon's exact identifier is set apart: another identifier that begins with it, or differs from
// it in case, is a name only the team could sign, and the team's signature (the requirement, and
// a release's flags) is the precondition for every one of these.
func TestTheDaemonAndTheCLIAreNotOurApps(t *testing.T) {
	for _, c := range []struct {
		id   string
		want bool
	}{
		{"app.outwright.mail", true},
		{"app.outwright.daemon", false},
		{"app.outwright.daemonx", true},
		{"app.outwright.daemon.evil", true},
		{"app.outwright.Agent", true},
		{"outwright", false},
		{"app.outwright", false},
		{"", false},
	} {
		if got := ourIdentifier(c.id); got != c.want {
			t.Errorf("%q: got %v, want %v", c.id, got, c.want)
		}
	}
}

func peerSatisfies(conn net.Conn, req string) bool {
	_, ok := peerIdentifier(conn, req)
	return ok
}
