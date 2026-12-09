// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build !(darwin || dragonfly || freebsd || netbsd || openbsd || linux || windows)

package cli

import "os"

// echoOff: a system whose terminal this CLI can't quiet reads no secret from it.
func echoOff(*os.File) (func(), error) { return nil, errCannotHide }
