// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"errors"
	"strconv"
	"strings"
)

// ErrWireID is text that is not an id of the kind asked for.
var ErrWireID = errors.New("model: not an id of this kind")

// Wire is the folder's id as the protocol carries it: opaque text, `f` and the number.
func (id FolderID) Wire() string { return "f" + strconv.FormatInt(int64(id), 10) }

// Wire is the message's id as the protocol carries it: opaque text, `m` and the number.
func (id MessageID) Wire() string { return "m" + strconv.FormatInt(int64(id), 10) }

// ThreadWire is the wire id of the thread this message is the first of: t and its number.
func (id MessageID) ThreadWire() string { return "t" + strconv.FormatInt(int64(id), 10) }

// ParseFolderID is the folder id Wire wrote; ErrWireID for anything else.
func ParseFolderID(text string) (FolderID, error) {
	n, err := parseWire(text, "f")
	return FolderID(n), err
}

// ParseMessageID is the message id Wire wrote; ErrWireID for anything else.
func ParseMessageID(text string) (MessageID, error) {
	n, err := parseWire(text, "m")
	return MessageID(n), err
}

// parseWire is the positive number after prefix, written as Wire writes it: decimal digits only,
// no sign and no leading zero.
func parseWire(text, prefix string) (int64, error) {
	digits, ok := strings.CutPrefix(text, prefix)
	if !ok || digits == "" || digits[0] == '0' {
		return 0, ErrWireID
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return 0, ErrWireID
		}
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, ErrWireID
	}
	return n, nil
}
