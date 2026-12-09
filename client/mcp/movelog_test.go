// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/fakes/wait"
)

func logLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func TestEachStepOfAMoveIsWrittenToTheLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.log")
	say := moveLog(path, 1<<20)
	say("one")
	say("two")
	lines := logLines(t, path)
	if len(lines) != 2 || !strings.HasSuffix(lines[0], "one") || !strings.HasSuffix(lines[1], "two") {
		t.Fatalf("the log holds %q, want the two steps in order", lines)
	}
	if lines[0] == "one" {
		t.Fatal("a step is written without when and by which process")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("the log is %v, want the owner's alone", info.Mode().Perm())
	}
}

func TestTheMoveLogIsTurnedOverAtItsLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.log")
	say := moveLog(path, 200)
	for range 20 {
		say(strings.Repeat("x", 40))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 200 {
		t.Fatalf("the log grew to %d octets past its limit of 200", info.Size())
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("the earlier steps were not kept beside it: %v", err)
	}
}

func TestNoMoveLogIsMadeWhereThereIsNoHome(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent")
	say := moveLog(filepath.Join(dir, "mcp.log"), 1<<20)
	say("one")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the missing home was made: %v", err)
	}
}

func TestASessionSaysWhatItWatchesAsItStarts(t *testing.T) {
	var mu sync.Mutex
	var said []string
	sw := newRig(t, nil).switcher(&fakeExe{st: oldBuild})
	sw.say = func(line string) {
		mu.Lock()
		said = append(said, line)
		mu.Unlock()
	}
	c := startSession(t, &fakeDaemon{catalog: catalogOf("about")}, sw)
	c.handshake()
	mu.Lock()
	defer mu.Unlock()
	if len(said) == 0 {
		t.Fatal("the session said nothing of the executable it watches")
	}
}

// endsPromptly runs a session on in, ends its context once it waits for input, and fails when
// the session does not end then: its wait for input runs an hour, and nothing comes on in.
func endsPromptly(t *testing.T, in io.Reader) {
	t.Helper()
	d := &fakeDaemon{catalog: catalogOf("about")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := make(chan struct{}, 1)
	sw := &switcher{interval: time.Hour, stat: func() (stamp, error) { return stamp{}, fs.ErrNotExist },
		onWait: func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}}
	outR, outW := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, outR) }()
	defer func() { _ = outR.Close() }()
	cat, _ := d.Catalog(ctx)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(ctx context.Context) (*sdk.Server, error) { return newServerWith(ctx, d, passThrough(cat)) },
			in, outW, nil, sw)
	}()
	wait.Recv(t, "the session to wait for input", waiting)
	cancel()
	wait.Recv(t, "the session to end once stopped", done)
}

func TestASessionOnAnyInputEndsPromptlyWhenStopped(t *testing.T) {
	inR, inW := io.Pipe()
	defer func() { _ = inW.Close() }()
	endsPromptly(t, io.MultiReader(bytes.NewReader(nil), inR))
}
