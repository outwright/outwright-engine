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
	"sync"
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
	buildMu sync.Mutex
	built   = map[string]string{}
	builds  string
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
	needsDaemon(t)
	buildMu.Lock()
	defer buildMu.Unlock()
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

// needsDaemon skips a test where the open daemon does not run: on the Mac only so far, elsewhere
// it refuses to start (cmd/outwrightd). Called on the test's own goroutine, the only one a skip ends.
func needsDaemon(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("outwrightd runs on macOS only")
	}
}

// buildDaemons builds the versions side by side, as the go tool shares its work between them.
func buildDaemons(t *testing.T, versions ...string) {
	t.Helper()
	needsDaemon(t)
	var group sync.WaitGroup
	for _, v := range versions {
		group.Add(1)
		go func() {
			defer group.Done()
			buildDaemon(t, v)
		}()
	}
	group.Wait()
}

func testHome(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "owc")
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "h")
	t.Cleanup(func() {
		_ = stopWithin(home, false, false, wait.Limit)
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
	opts = append([]Option{WithDaemon(daemon), WithVersion(clientVersion), WithWait(wait.Limit)}, opts...)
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

// The client library against real daemons: one home for the long story of a daemon (started,
// reused, a stale one replaced, controlled, gone), and the other homes the few things that need a
// daemon of their own.
func TestAClientStartsUsesAndStopsADaemon(t *testing.T) {
	buildDaemons(t, "0.2.0", "0.3.0", "dev-1")
	home := testHome(t)
	var c *Client
	t.Cleanup(func() {
		if c != nil {
			c.Close()
		}
	})
	dial := func(t *testing.T, daemon, client string, opts ...Option) *Client {
		t.Helper()
		cl, err := dialTestDaemon(t, home, daemon, client, opts...)
		if err != nil {
			t.Fatal(err)
		}
		return cl
	}

	if !t.Run("a dial with no daemon running starts one and a second client reaches the same one", func(t *testing.T) {
		if _, err := dialTestDaemon(t, home, "0.2.0", "0.2.0", NoStart()); err == nil {
			t.Fatal("a dial that may not start the daemon reached one")
		}
		if _, err := os.Stat(protocol.SocketPath(home)); err == nil {
			t.Fatal("a daemon was started")
		}
		c = dial(t, "0.2.0", "0.2.0")
		if v := about(t, c); v != "0.2.0" {
			t.Fatalf("daemon %q", v)
		}
		again := dial(t, "0.2.0", "0.2.0")
		defer again.Close()
		if v := about(t, again); v != "0.2.0" {
			t.Fatalf("daemon %q", v)
		}
	}) {
		return
	}
	if !t.Run("job control reaches a daemon older than the client without replacing it", func(t *testing.T) {
		jc := dial(t, "0.3.0", "0.3.0", JobControl())
		defer jc.Close()
		if jc.DaemonVersion() != "0.2.0" {
			t.Fatalf("job control replaced the daemon: %q", jc.DaemonVersion())
		}
		if _, err := jc.Jobs(ctx(t)); err != nil {
			t.Fatal(err)
		}
	}) {
		return
	}
	if !t.Run("a newer client replaces the stale daemon, and a newer daemon serves an older client", func(t *testing.T) {
		c.Close()
		c = dial(t, "0.3.0", "0.3.0")
		if v := about(t, c); v != "0.3.0" {
			t.Fatalf("still the stale daemon: %q", v)
		}
		older := dial(t, "0.2.0", "0.2.0")
		defer older.Close()
		if v := about(t, older); v != "0.3.0" {
			t.Fatalf("an older client replaced a newer daemon: %q", v)
		}
	}) {
		return
	}
	if !t.Run("the catalog and the jobs are asked, and an unknown job is not cancelled", func(t *testing.T) {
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
	}) {
		return
	}
	if !t.Run("settings are read and set, a refusal carries the daemon's code where it gave one, and a bogus rule is refused before anyone is asked", func(t *testing.T) {
		snap, err := c.Settings(ctx(t), protocol.SettingsRequest{Operation: protocol.SettingsGet})
		if err != nil || !strings.Contains(string(snap.Snapshot), `"key":"focused"`) {
			t.Fatalf("snapshot %s %v", snap.Snapshot, err)
		}
		set, err := c.Settings(ctx(t), protocol.SettingsRequest{Operation: protocol.SettingsSet, Key: "focused", Value: json.RawMessage(`false`)})
		if err != nil || string(set.Value) != "false" {
			t.Fatalf("set %s %v", set.Value, err)
		}
		for _, bad := range []protocol.SettingsRequest{
			{Operation: protocol.SettingsSet, Key: "nope", Value: json.RawMessage(`1`)},
			{Operation: protocol.SettingsSet, Key: "gate.a1.send", Value: json.RawMessage(`"bogus"`)},
		} {
			if _, err := c.Settings(ctx(t), bad); err == nil {
				t.Errorf("%s was set", bad.Key)
			}
		}
		var ce *ControlError
		err = controlError(&acp.RequestError{Code: -32000, Message: "the owner said no", Data: map[string]any{"code": "declined"}})
		if !errors.As(err, &ce) || ce.Code != "declined" {
			t.Fatalf("%v", err)
		}
		err = controlError(acp.NewInvalidParams(map[string]any{"error": "no setting \"x\""}))
		if errors.As(err, &ce) || err == nil || err.Error() != `no setting "x"` {
			t.Fatalf("%v", err)
		}
	}) {
		return
	}
	if !t.Run("daemons started together leave one", func(t *testing.T) {
		race := testHome(t)
		daemon := buildDaemon(t, "0.3.0")
		var cmds []*exec.Cmd
		for range 3 {
			cmd := exec.Command(daemon)
			cmd.Env = append(os.Environ(), "OUTWRIGHT_HOME="+race)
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
			if err := wait.Recv(t, "a losing daemon to exit", exited); err != nil {
				t.Fatalf("a daemon that lost exited with %v", err)
			}
		}
		// The winner opens its store before it listens: wait for it as a client does.
		var winner *Client
		dialing := ctx(t)
		wait.Until(t, "the winner to answer", func() bool {
			var err error
			winner, err = Dial(dialing, race, NoStart())
			return err == nil
		})
		winner.Close()
		_ = stopWithin(race, false, false, wait.Limit)
		wait.Recv(t, "the winner to end", exited)
	}) {
		return
	}
	if !t.Run("a development build and a stamped one leave each other's daemon, and a development build starts none on the owner's home", func(t *testing.T) {
		for _, pair := range [][2]string{{"0.3.0", "dev-1"}, {"dev-1", "0.3.0"}} {
			running, other := pair[0], pair[1]
			h := testHome(t)
			first, err := dialTestDaemon(t, h, running, running)
			if err != nil {
				t.Fatal(err)
			}
			first.Close()
			if _, err := dialTestDaemon(t, h, other, other); !errors.Is(err, ErrMismatch) {
				t.Fatalf("a %s client on a %s daemon: got %v, want the mismatch", other, running, err)
			}
			again, err := dialTestDaemon(t, h, running, running)
			if err != nil {
				t.Fatal(err)
			}
			if v := about(t, again); v != running {
				t.Fatalf("a %s client replaced the %s daemon with %q", other, running, v)
			}
			again.Close()
		}
		t.Setenv("HOME", t.TempDir())
		t.Setenv("OUTWRIGHT_HOME", "")
		owners, err := protocol.OwnersHome()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stopWithin(owners, false, false, wait.Limit) })
		if _, err := dialTestDaemon(t, owners, "dev-1", "dev-1"); !errors.Is(err, ErrDevOnOwnersHome) {
			t.Fatalf("got %v, want the refusal", err)
		}
		if _, err := os.Stat(protocol.SocketPath(owners)); !os.IsNotExist(err) {
			t.Fatalf("a daemon was started on the owner's home: %v", err)
		}
	}) {
		return
	}
	if !t.Run("a call given up by its caller is no broken connection, and one to a gone daemon was never sent", func(t *testing.T) {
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
		if err := stopWithin(home, false, false, wait.Limit); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Run(ctx(t), protocol.CommandRequest{Command: "about"}, nil); !errors.Is(err, ErrNotSent) {
			t.Errorf("run: %v", err)
		}
		if _, err := c.Settings(ctx(t), protocol.SettingsRequest{Operation: protocol.SettingsGet}); !errors.Is(err, ErrNotSent) {
			t.Errorf("settings: %v", err)
		}
		if _, err := Dial(ctx(t), home, NoStart()); err == nil {
			t.Error("a daemon answers after Stop")
		}
	}) {
		return
	}
}
