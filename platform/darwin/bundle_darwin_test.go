// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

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

// The app and the command line start the daemon through Contents/Helpers/outwrightd, a link into
// its own bundle. Started that way the process's main bundle would be Contents/Helpers, which has
// no identifier, and the notification centre refuses it; the daemon starts itself again through
// the link's target, so its main bundle is its own and notifications can be asked for.
func TestStartedThroughALinkTheDaemonIsItsOwnBundle(t *testing.T) {
	want := "bundle=org.example.outwright.daemon served=true"
	if got := asDaemon(t, "Contents/Helpers/outwrightd"); got != "start\nstart\n"+want {
		t.Fatalf("through the link: got %q, want it started again and %q", got, want)
	}
	// Started by its own path it is already its own bundle, and runs on without starting again.
	if got := asDaemon(t, "Contents/Helpers/Outwright Daemon.app/Contents/MacOS/outwrightd"); got != "start\n"+want {
		t.Fatalf("by its own path: got %q, want %q", got, "start\n"+want)
	}
}

// A bare executable (a build in .build, a test binary) is in no bundle: it runs on as it is,
// without notifications.
func TestABareExecutableRunsOnWithoutABundle(t *testing.T) {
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
}
