// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build !unix && !windows

package mcp

import (
	"context"
	"io"
	"os"
)

func inode(os.FileInfo) uint64 { return 0 }

// newSwitcher runs the new executable beside this process, as on Windows.
func newSwitcher(exe string) *switcher { return childSwitcher(exe) }

func readHandover(int) []byte { return nil }

func sourceFor(ctx context.Context, in io.Reader) source { return newReaderSource(ctx, in) }
