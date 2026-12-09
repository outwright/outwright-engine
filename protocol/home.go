// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

import (
	"fmt"
	"os"
	"path/filepath"
)

// DefaultHome is where the daemon keeps its socket, lock, log and store: $OUTWRIGHT_HOME, else
// the user's application data (on the Mac ~/Library/Application Support/Outwright).
func DefaultHome() (string, error) {
	if h := os.Getenv("OUTWRIGHT_HOME"); h != "" {
		return h, nil
	}
	return OwnersHome()
}

// OwnersHome is the owner's own home, where the app's daemon keeps the owner's mail:
// Outwright in the user's configuration folder (Application Support on the Mac), whatever
// OUTWRIGHT_HOME says.
func OwnersHome() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("protocol: no home: %w", err)
	}
	return filepath.Join(dir, "Outwright"), nil
}

// SocketPath is the daemon's socket in home.
func SocketPath(home string) string { return filepath.Join(home, "daemon.sock") }

// LockPath is the file whose lock decides the one daemon per home; it holds that daemon's pid.
func LockPath(home string) string { return filepath.Join(home, "daemon.lock") }
