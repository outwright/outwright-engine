// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package files

import (
	"testing"

	"golang.org/x/sys/unix"
)

// A saved file is marked as a download, so Gatekeeper checks it when it is opened.
func TestASavedFileIsMarkedADownload(t *testing.T) {
	path, err := SaveNew(t.TempDir(), "a.pdf", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := unix.Getxattr(path, "com.apple.quarantine", make([]byte, 128)); err != nil || n == 0 {
		t.Fatalf("no quarantine mark: %d, %v", n, err)
	}
}
