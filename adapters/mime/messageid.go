// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"crypto/rand"
	"fmt"
	"strings"
)

// NewMessageID is a new Message-ID on the sending address's domain (the app's
// ComposeModel.mintMessageID): a random UUID at the domain, or at outwright.invalid when from has
// none or one a message cannot carry.
func NewMessageID(from string) string {
	if at := strings.LastIndexByte(from, '@'); at >= 0 && at+1 < len(from) {
		if id := randomUUID() + "@" + from[at+1:]; CanWriteMessageID(id) {
			return id
		}
	}
	return randomUUID() + "@outwright.invalid"
}

// randomUUID is a random version 4 UUID's text, upper-case as Foundation writes it.
func randomUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%X-%X-%X-%X-%X", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
