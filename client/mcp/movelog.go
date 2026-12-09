// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// moveLogName is the file in the Outwright home that the MCP servers write each step of a move
// to: an agent's client keeps a running server's error output where the owner cannot read it
// (Claude Code writes it to its log only when the server failed), so the steps go here as well.
const moveLogName = "mcp.log"

// moveLogLimit is the size the move log is turned over at, the earlier lines kept as mcp.log.1.
const moveLogLimit = 1 << 20

// moveLog is a say that appends each line to the log at path, with when and by which process;
// past limit octets the log becomes path.1 and starts afresh. A folder that is not there is not
// made, and a line that cannot be written is let go: the log never stops a session.
func moveLog(path string, limit int64) func(line string) {
	pid := os.Getpid()
	return func(line string) {
		if _, err := os.Stat(filepath.Dir(path)); err != nil {
			return
		}
		entry := fmt.Sprintf("%s pid %d %s\n", time.Now().Format(time.RFC3339Nano), pid, line)
		if info, err := os.Stat(path); err == nil && info.Size() > 0 && info.Size()+int64(len(entry)) > limit {
			_ = os.Rename(path, path+".1")
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		_, _ = f.WriteString(entry)
		_ = f.Close()
	}
}

// sayBoth says each line to the error output and to the move log at path.
func sayBoth(path string) func(line string) {
	toLog := moveLog(path, moveLogLimit)
	return func(line string) {
		sayToStderr(line)
		toLog(line)
	}
}
