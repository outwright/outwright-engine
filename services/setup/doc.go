// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package setup brings a setup here and takes one elsewhere: by the setup file, or by the direct
// move between two devices at hand, found on the local network through platform.Neighbours. A
// build registers its parts (Registry); the Exchange walks them, asks the owner each difference
// one at a time through an Asker, and remembers the answers in the secret store (Memory).
package setup
