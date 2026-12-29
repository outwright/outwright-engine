// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package mcp

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o755); err != nil {
		t.Fatal(err)
	}
}

func answerText(m map[string]any) string {
	res, _ := m["result"].(map[string]any)
	sc, _ := res["structuredContent"].(map[string]any)
	s, _ := sc["answer"].(string)
	return s
}

// The test binary, copied, stands in for outwright mcp: replaced on disk, the process it runs as
// becomes the new file (the same pid), the session handed over through the real channel.
func TestARealExecTakesTheSessionOver(t *testing.T) {
	// An initialize near the largest a session keeps, beyond what a pipe holds on the Mac.
	realExec(t, strings.Repeat("x", 60<<10))
}

func realExec(t *testing.T, pad string) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "outwright")
	copyFile(t, self, exe)
	cmd := exec.Command(exe, "-test.run=^$")
	cmd.Env = slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(e, handoverEnv+"=") })
	cmd.Env = append(cmd.Env, helperEnv+"=1", "OUTWRIGHT_HOME="+filepath.Join(dir, "home"))
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	c := &lineClient{t: t, in: in, got: make(chan map[string]any, 64), pad: pad}
	go func(r io.Reader) {
		dec := json.NewDecoder(r)
		for {
			var m map[string]any
			if dec.Decode(&m) != nil {
				close(c.got)
				return
			}
			c.got <- m
		}
	}(out)
	c.handshake()
	initID := c.id
	id, line := c.callLine("about")
	c.write(line)
	before := answerText(c.await("the first call", answerTo(id)))
	if !strings.Contains(before, "resumed=false") {
		t.Fatalf("the first process answered %q", before)
	}
	pid, _, _ := strings.Cut(before, " ")

	// A call in part, holding a secret, when the file is replaced.
	c.id++
	id = c.id
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": "about", "arguments": map[string]any{}, "_meta": map[string]any{"note": carriedSecret}}})
	half := len(b) - 3
	c.write(b[:half])
	next := filepath.Join(dir, "outwright.new")
	copyFile(t, self, next)
	if err := os.Rename(next, exe); err != nil {
		t.Fatal(err)
	}
	// Each look at the executable is the test's: one signal, one look.
	c.awaitLooking("the tools' change", isToolsChange, func() { _ = cmd.Process.Signal(lookSignal) })
	c.write(append(b[half:], '\n'))
	after := answerText(c.await("the carried call", answerTo(id)))
	if !strings.HasPrefix(after, pid+" ") || !strings.Contains(after, "resumed=true") {
		t.Fatalf("after the move %q answered, want the same process (%s) as the new file", after, pid)
	}
	if !strings.Contains(after, "leaked=false") {
		t.Fatalf("the new process's environment holds the carried call: %q", after)
	}
	if got := c.toolNames(); !slices.Equal(got, []string{"about", "mail_search"}) {
		t.Fatalf("after the move the tools are %v, want the new process's", got)
	}
	changes := 0
	for _, m := range c.seen {
		if isToolsChange(m) {
			changes++
		}
	}
	if n := c.answers(initID); n != 1 || changes != 1 {
		t.Fatalf("the client was answered initialize %d times and told of the tools' change %d times, want once each", n, changes)
	}
}
