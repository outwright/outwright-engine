// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build windows

package mcp

import (
	"context"
	"io"
	"os"
)

func inode(os.FileInfo) uint64 { return 0 }

// newSwitcher moves the session to exe beside this process: Windows has no exec, so the new
// executable runs as a child, handed the handshake on its input, and this process passes the
// client's input to it and its output to the client.
func newSwitcher(exe string) *switcher { return childSwitcher(exe) }

func readHandover(int) []byte { return nil }

func sourceFor(ctx context.Context, in io.Reader) source { return newReaderSource(ctx, in) }
