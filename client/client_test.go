// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// buildDaemon builds the open outwrightd stamped with version, once per test binary and version,
// into builds, which TestMain removes when the tests are done. A run cut short (interrupted, timed
// out) skips that and every test's Stop: its daemons run on, and the next run stops them
// (sweepLeftovers).
var (
	built  = map[string]string{}
	builds string
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "owd")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	builds = dir
	sweepLeftovers(filepath.Dir(dir))
	_ = os.WriteFile(filepath.Join(dir, testerFile), []byte(strconv.Itoa(os.Getpid())), 0o600)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// testerFile, in a run's builds folder, holds the pid of the test binary that made it.
const testerFile = "tester.pid"

// sweepLeftovers stops the daemons of every earlier run in tmp whose test binary is gone, and
// removes its builds. A run still going (another checkout's) has its binary alive and is left.
func sweepLeftovers(tmp string) {
	dirs, _ := filepath.Glob(filepath.Join(tmp, "owd*"))
	for _, dir := range dirs {
		data, err := os.ReadFile(filepath.Join(dir, testerFile))
		if err != nil {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || pid <= 0 || !gone(pid) {
			continue
		}
		// Every daemon this run built runs from dir.
		_ = exec.Command("pkill", "-f", dir+string(filepath.Separator)).Run()
		_ = os.RemoveAll(dir)
	}
}

// gone is whether no process has pid.
func gone(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return true
	}
	return errors.Is(p.Signal(syscall.Signal(0)), os.ErrProcessDone)
}

func buildDaemon(t *testing.T, version string) string {
	t.Helper()
	// The open daemon runs on the Mac only so far; elsewhere it refuses to start (cmd/outwrightd).
	if runtime.GOOS != "darwin" {
		t.Skip("outwrightd runs on macOS only")
	}
	if p, ok := built[version]; ok {
		return p
	}
	path := filepath.Join(builds, version, "outwrightd")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-o", path,
		"-ldflags", "-X github.com/outwright/outwright-engine/compose.Version="+version,
		"github.com/outwright/outwright-engine/cmd/outwrightd")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building outwrightd: %v\n%s", err, out)
	}
	built[version] = path
	return path
}

func testHome(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "owc")
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "h")
	t.Cleanup(func() {
		_ = Stop(home)
		_ = os.RemoveAll(dir)
	})
	return home
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	return wait.Context(t)
}

// Build time belongs to fixture setup, not the daemon connection deadline.
func dialTestDaemon(t *testing.T, home, daemonVersion, clientVersion string, opts ...Option) (*Client, error) {
	t.Helper()
	daemon := buildDaemon(t, daemonVersion)
	opts = append([]Option{WithDaemon(daemon), WithVersion(clientVersion)}, opts...)
	return Dial(ctx(t), home, opts...)
}

func about(t *testing.T, c *Client) string {
	t.Helper()
	end, err := c.Run(ctx(t), protocol.CommandRequest{Command: "about"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(end.Payload, &p); err != nil {
		t.Fatalf("about %+v: %v", end, err)
	}
	return p.Version
}

func TestDialStartsTheDaemon(t *testing.T) {
	home := testHome(t)
	c, err := dialTestDaemon(t, home, "0.3.0", "0.3.0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if v := about(t, c); v != "0.3.0" {
		t.Fatalf("daemon %q", v)
	}
	// A second client reaches the same daemon instead of starting another.
	again, err := dialTestDaemon(t, home, "0.3.0", "0.3.0")
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if v := about(t, again); v != "0.3.0" {
		t.Fatalf("daemon %q", v)
	}
}

func TestStaleDaemonIsReplaced(t *testing.T) {
	home := testHome(t)
	old, err := dialTestDaemon(t, home, "0.2.0", "0.2.0")
	if err != nil {
		t.Fatal(err)
	}
	old.Close()
	c, err := dialTestDaemon(t, home, "0.3.0", "0.3.0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if v := about(t, c); v != "0.3.0" {
		t.Fatalf("still the stale daemon: %q", v)
	}
}

// A development build and a stamped one never replace each other's daemon: a dev CLI reaching the
// app's daemon (or the app's CLI a dev daemon) refuses with the mismatch and leaves it running, so a
// dev daemon never opens the owner's real store.
func TestADevBuildAndAStampedOneLeaveEachOthersDaemon(t *testing.T) {
	for _, pair := range [][2]string{{"0.3.0", "dev-1"}, {"dev-1", "0.3.0"}} {
		running, other := pair[0], pair[1]
		home := testHome(t)
		first, err := dialTestDaemon(t, home, running, running)
		if err != nil {
			t.Fatal(err)
		}
		first.Close()
		if _, err := dialTestDaemon(t, home, other, other); !errors.Is(err, ErrMismatch) {
			t.Fatalf("a %s client on a %s daemon: got %v, want the mismatch", other, running, err)
		}
		again, err := dialTestDaemon(t, home, running, running)
		if err != nil {
			t.Fatal(err)
		}
		if v := about(t, again); v != running {
			t.Fatalf("a %s client replaced the %s daemon with %q", other, running, v)
		}
		again.Close()
	}
}

// A development build never starts its daemon on the owner's own home (Application Support's
// Outwright), where the app's daemon keeps the owner's real store: with none running it refuses,
// and nothing is started there.
func TestADevBuildStartsNoDaemonOnTheOwnersHome(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OUTWRIGHT_HOME", "")
	owners, err := protocol.OwnersHome()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Stop(owners) })
	if _, err := dialTestDaemon(t, owners, "dev-1", "dev-1"); !errors.Is(err, ErrDevOnOwnersHome) {
		t.Fatalf("got %v, want the refusal", err)
	}
	if _, err := os.Stat(protocol.SocketPath(owners)); !os.IsNotExist(err) {
		t.Fatalf("a daemon was started on the owner's home: %v", err)
	}
}

func TestNewerDaemonServesAnOlderClient(t *testing.T) {
	home := testHome(t)
	first, err := dialTestDaemon(t, home, "0.3.0", "0.3.0")
	if err != nil {
		t.Fatal(err)
	}
	first.Close()
	c, err := dialTestDaemon(t, home, "0.2.0", "0.2.0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if v := about(t, c); v != "0.3.0" {
		t.Fatalf("an older client replaced a newer daemon: %q", v)
	}
}

func TestCatalogAndJobs(t *testing.T) {
	home := testHome(t)
	c, err := dialTestDaemon(t, home, "0.3.0", "0.3.0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cat, err := c.Catalog(ctx(t))
	if err != nil || !slices.Contains(cat.Names, "about") {
		t.Fatalf("catalog %+v %v", cat, err)
	}
	jobs, err := c.Jobs(ctx(t))
	if err != nil || len(jobs) != 0 {
		t.Fatalf("jobs %+v %v", jobs, err)
	}
	if _, err := c.Cancel(ctx(t), "nope"); err == nil {
		t.Fatal("cancelling an unknown job succeeded")
	}
}

func TestDaemonNotRunningIsNotStartedByStatus(t *testing.T) {
	home := testHome(t)
	if _, err := dialTestDaemon(t, home, "0.3.0", "0.3.0", NoStart()); err == nil {
		t.Fatal("a dial that may not start the daemon reached one")
	}
	if _, err := os.Stat(protocol.SocketPath(home)); err == nil {
		t.Fatal("a daemon was started")
	}
}

func TestDaemonsStartedTogetherLeaveOne(t *testing.T) {
	daemon := buildDaemon(t, "0.3.0")
	for round := range 3 {
		home := testHome(t)
		var cmds []*exec.Cmd
		for range 3 {
			cmd := exec.Command(daemon)
			cmd.Env = append(os.Environ(), "OUTWRIGHT_HOME="+home)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			cmds = append(cmds, cmd)
		}
		exited := make(chan error, 3)
		for _, cmd := range cmds {
			go func() { exited <- cmd.Wait() }()
		}
		for range 2 {
			if err := wait.Recv(t, fmt.Sprintf("round %d: a losing daemon to exit", round), exited); err != nil {
				t.Fatalf("round %d: a daemon that lost exited with %v", round, err)
			}
		}
		// The winner opens its store before it listens: wait for it as a client does.
		var c *Client
		dialing := ctx(t)
		wait.Until(t, fmt.Sprintf("round %d: the winner to answer", round), func() bool {
			var err error
			c, err = Dial(dialing, home, NoStart())
			return err == nil
		})
		c.Close()
		_ = Stop(home)
		<-exited
	}
}

func TestJobControlReachesAStaleDaemonWithoutStoppingIt(t *testing.T) {
	home := testHome(t)
	old, err := dialTestDaemon(t, home, "0.2.0", "0.2.0")
	if err != nil {
		t.Fatal(err)
	}
	old.Close()
	c, err := dialTestDaemon(t, home, "0.3.0", "0.3.0", JobControl())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.DaemonVersion() != "0.2.0" {
		t.Fatalf("job control replaced the daemon: %q", c.DaemonVersion())
	}
	if _, err := c.Jobs(ctx(t)); err != nil {
		t.Fatal(err)
	}
}

// The settings control: get answers the snapshot, set changes a key and answers its value, and a
// refusal comes back as an error carrying the daemon's code where it gave one.
func TestSettingsGetAndSet(t *testing.T) {
	home := testHome(t)
	c, err := dialTestDaemon(t, home, "0.3.0", "0.3.0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	snap, err := c.Settings(ctx(t), protocol.SettingsRequest{Operation: protocol.SettingsGet})
	if err != nil || !strings.Contains(string(snap.Snapshot), `"key":"focused"`) {
		t.Fatalf("snapshot %s %v", snap.Snapshot, err)
	}
	set, err := c.Settings(ctx(t), protocol.SettingsRequest{Operation: protocol.SettingsSet, Key: "focused", Value: json.RawMessage(`false`)})
	if err != nil || string(set.Value) != "false" {
		t.Fatalf("set %s %v", set.Value, err)
	}
	if _, err := c.Settings(ctx(t), protocol.SettingsRequest{Operation: protocol.SettingsSet, Key: "nope", Value: json.RawMessage(`1`)}); err == nil {
		t.Fatal("an unknown key was set")
	}
	// A rule that is not one is refused before the owner is asked.
	if _, err := c.Settings(ctx(t), protocol.SettingsRequest{Operation: protocol.SettingsSet, Key: "gate.a1.send", Value: json.RawMessage(`"bogus"`)}); err == nil {
		t.Fatal("a bogus rule was set")
	}
}

// A refusal with one of the protocol's codes (-32000, data.code) is a *ControlError; any other
// is the daemon's detail.
func TestAControlRefusalCarriesItsCode(t *testing.T) {
	var ce *ControlError
	err := controlError(&acp.RequestError{Code: -32000, Message: "the owner said no", Data: map[string]any{"code": "declined"}})
	if !errors.As(err, &ce) || ce.Code != "declined" {
		t.Fatalf("%v", err)
	}
	err = controlError(acp.NewInvalidParams(map[string]any{"error": "no setting \"x\""}))
	if errors.As(err, &ce) || err == nil || err.Error() != `no setting "x"` {
		t.Fatalf("%v", err)
	}
}

// A call over a connection whose daemon has gone never reached it, and says so (#158): the
// caller may then dial again and send it there, whatever its class.
func TestACallToAGoneDaemonWasNotSent(t *testing.T) {
	home := testHome(t)
	c, err := dialTestDaemon(t, home, "0.3.0", "0.3.0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := Stop(home); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Run(ctx(t), protocol.CommandRequest{Command: "about"}, nil); !errors.Is(err, ErrNotSent) {
		t.Errorf("run: %v", err)
	}
	if _, err := c.Settings(ctx(t), protocol.SettingsRequest{Operation: protocol.SettingsGet}); !errors.Is(err, ErrNotSent) {
		t.Errorf("settings: %v", err)
	}
}

// A call given up by its caller over a live connection is no broken one: it is not taken as
// never sent, so nothing closes the connection other calls share.
func TestAGivenUpCallIsNotTakenAsNotSent(t *testing.T) {
	home := testHome(t)
	c, err := dialTestDaemon(t, home, "0.3.0", "0.3.0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	gone, cancel := context.WithCancel(ctx(t))
	cancel()
	if _, err := c.Run(gone, protocol.CommandRequest{Command: "about"}, nil); err == nil || errors.Is(err, ErrNotSent) {
		t.Errorf("run: %v", err)
	}
	if _, err := c.Settings(gone, protocol.SettingsRequest{Operation: protocol.SettingsGet}); err == nil || errors.Is(err, ErrNotSent) {
		t.Errorf("settings: %v", err)
	}
	if v := about(t, c); v != "0.3.0" {
		t.Errorf("daemon %q", v)
	}
}
