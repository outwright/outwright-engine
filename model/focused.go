// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import "strings"

// ClassifyFocused sorts incoming mail into Focused and Other. An override wins. Else Focused when
// the sender is somebody the owner writes to, or the message replies in a thread the owner took
// part in, or the message is not bulk. Else Other. correspondents and overrides are keyed by
// lowercase address.
func ClassifyFocused(from Address, isBulk, isReplyToOwn bool, correspondents map[string]bool, overrides map[string]InboxClass) InboxClass {
	key := strings.ToLower(from.Email)
	if forced, ok := overrides[key]; ok {
		return forced
	}
	if correspondents[key] || isReplyToOwn || !isBulk {
		return InboxFocused
	}
	return InboxOther
}
