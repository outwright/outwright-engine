// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build darwin || dragonfly || freebsd || netbsd || openbsd || linux

package cli

import (
	"os"
	"syscall"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// leftOpenInputGivesNoText reads a message's text from a socket nobody writes to or closes, as a
// runner may hand a command for its input: the read must not wait, and gives no text.
func leftOpenInputGivesNoText(t *testing.T) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	sock, other := os.NewFile(uintptr(fds[0]), "sock"), os.NewFile(uintptr(fds[1]), "other")
	defer sock.Close()
	defer other.Close()
	done := make(chan map[string]string, 1)
	go func() {
		params := map[string]string{}
		_ = textFromInput(params, sock)
		done <- params
	}()
	if params := wait.Recv(t, "the input taken from a socket left open (one read never ends)", done); params["text"] != "" {
		t.Errorf("a socket gave text %q", params["text"])
	}
}
