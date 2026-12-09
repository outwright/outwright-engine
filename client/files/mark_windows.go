// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package files

import "os"

// MarkDownloaded marks a saved file as come from the internet (its Zone.Identifier stream, the Mark
// of the Web), as a browser marks a download. A file that cannot be marked stays as it is.
func MarkDownloaded(path string) {
	_ = os.WriteFile(path+":Zone.Identifier", []byte("[ZoneTransfer]\r\nZoneId=3\r\n"), 0o600)
}
