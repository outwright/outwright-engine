// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build !(darwin || dragonfly || freebsd || netbsd || openbsd || linux)

package cli

import "testing"

// leftOpenInputGivesNoText has no sockets of this kind to leave open here.
func leftOpenInputGivesNoText(*testing.T) {}
