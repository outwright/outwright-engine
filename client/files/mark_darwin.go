// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package files

import (
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// MarkDownloaded marks a saved file as come from elsewhere (com.apple.quarantine), as a browser
// marks a download, so Gatekeeper checks it when it is opened. A file that cannot be marked stays
// as it is.
func MarkDownloaded(path string) {
	value := fmt.Sprintf("0081;%x;Outwright;", time.Now().Unix())
	_ = unix.Setxattr(path, "com.apple.quarantine", []byte(value), 0)
}
