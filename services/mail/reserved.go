// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import "strings"

// isReserved is whether name is one of the reserved folder names, case aside.
func isReserved(reserved []string, name string) bool {
	for _, r := range reserved {
		if r != "" && strings.EqualFold(r, name) {
			return true
		}
	}
	return false
}

// reservedIMAPPath is whether an IMAP path is a reserved folder at the top of the mailbox, or a
// folder under one: the top being the server's root or the prefix its folders live under
// ("INBOX." on a server that keeps them under the Inbox).
func reservedIMAPPath(reserved []string, path, prefix, delimiter string) bool {
	if len(reserved) == 0 {
		return false
	}
	for _, under := range []string{"", prefix} {
		if len(path) < len(under) || !strings.EqualFold(path[:len(under)], under) {
			continue
		}
		top := path[len(under):]
		if delimiter != "" {
			top, _, _ = strings.Cut(top, delimiter)
		}
		if isReserved(reserved, top) {
			return true
		}
	}
	return false
}
