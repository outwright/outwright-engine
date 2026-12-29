// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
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

func peerSatisfies(conn net.Conn, req string) bool {
	_, ok := peerIdentifier(conn, req)
	return ok
}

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

// bundleHelperEnv makes the test binary, started as the daemon, report its main bundle instead of
// running the tests.
const bundleHelperEnv = "OUTWRIGHT_TEST_BUNDLE_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(bundleHelperEnv) == "1" {
		// Once per start of the process image: twice when it started itself again.
		fmt.Println("start")
		OwnBundle()
		fmt.Printf("bundle=%s served=%v\n", mainBundleIdentifier(), mainBundleServed())
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// asDaemon copies this test binary in as the daemon of a temporary Outwright.app and runs it
// through path (relative to the app), answering what it reports of its main bundle.
func asDaemon(t *testing.T, path string) string {
	t.Helper()
	app := layout(t, daemonPlist)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	copyFile(t, self, filepath.Join(app, "Contents", "Helpers", "Outwright Daemon.app", "Contents", "MacOS", "outwrightd"))
	cmd := exec.Command(filepath.Join(app, path))
	cmd.Env = append(os.Environ(), bundleHelperEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	src, err := os.Open(from)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestTheMacPeerAndBundle is how the daemon knows its own app: the peer check on a socket, the
// signed requirement and the identifiers that count, and the bundle the daemon runs in.
func TestTheMacPeerAndBundle(t *testing.T) {
	if !t.Run("a peer is checked by its signed code and is ours only when a release could have signed it", func(t *testing.T) {
		server, _ := unixPair(t)
		if NewPeers("ABCDE12345").IsOurApp(server) {
			t.Fatal("an unsigned test binary passed as Outwright's app")
		}
		// The test binary is ad hoc signed by the linker; "always" passes only once the audit token
		// has led to the peer's code and its signature checked valid.
		if !peerSatisfies(server, `always`) {
			t.Fatal("the peer's code was not found from its audit token")
		}
		if peerSatisfies(server, `identifier "app.outwright.mac"`) {
			t.Fatal("a requirement the peer does not meet passed")
		}
		id, ok := peerIdentifier(server, "always")
		if !ok || id == "" {
			t.Fatal("the peer's signed identifier was not read")
		}
		if (&Peers{requirement: "always"}).IsOurApp(server) {
			t.Fatalf("a peer signed as %q passed as Outwright's app", id)
		}
		for _, team := range []string{"", "abc", `X" or always or "`} {
			if NewPeers(team).IsOurApp(server) {
				t.Fatalf("team %q verified a peer", team)
			}
		}
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		if NewPeers("ABCDE12345").IsOurApp(a) {
			t.Fatal("an in-process pipe passed as Outwright's app")
		}
	}) {
		return
	}

	if !t.Run("the requirement compiles, and only a release-signed app with an Outwright identifier is ours", func(t *testing.T) {
		if !requirementCompiles(requirement("ABCDE12345")) || !requirementCompiles(storeRequirement) {
			t.Fatalf("a requirement does not compile: %s, %s", requirement("ABCDE12345"), storeRequirement)
		}
		// Never one with get-task-allow, which a debugger could take over; Developer ID needs the hardened runtime.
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
		// The daemon's own bundle and the command line are never one of Outwright's apps.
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
	}) {
		return
	}

	if !t.Run("the requirement holds for an app Apple signs for the Store and for one with a Developer ID", func(t *testing.T) {
		for _, fromStore := range []bool{true, false} {
			t.Run(fmt.Sprintf("store=%v", fromStore), func(t *testing.T) {
				app, team := signedApp(t, fromStore)
				if !satisfies(app, requirement(team)) {
					t.Fatalf("%s, team %s, does not meet %s", app, team, requirement(team))
				}
				if satisfies(app, requirement("ZZZZZZZZZZ")) {
					t.Fatal("another team's requirement passed")
				}
			})
		}
	}) {
		return
	}

	t.Run("the daemon runs in its own bundle through the link, by its own path, and as a bare executable in none", func(t *testing.T) {
		want := "bundle=org.example.outwright.daemon served=true"
		if got := asDaemon(t, "Contents/Helpers/outwrightd"); got != "start\nstart\n"+want {
			t.Fatalf("through the link: got %q, want it started again and %q", got, want)
		}
		// Started by its own path it is already its own bundle, and runs on without starting again.
		if got := asDaemon(t, "Contents/Helpers/Outwright Daemon.app/Contents/MacOS/outwrightd"); got != "start\n"+want {
			t.Fatalf("by its own path: got %q, want %q", got, "start\n"+want)
		}
		// A bare executable (a build in .build, a test binary) is in no bundle: it runs on as it is, without notifications.
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		bare := filepath.Join(dir, "outwrightd")
		copyFile(t, self, bare)
		link := filepath.Join(dir, "link")
		if err := os.Symlink(bare, link); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(link)
		cmd.Env = append(os.Environ(), bundleHelperEnv+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if got := strings.TrimSpace(string(out)); got != "start\nbundle= served=false" {
			t.Fatalf("got %q", got)
		}
	})
}
