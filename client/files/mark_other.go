// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build !darwin && !windows

package files

// MarkDownloaded does nothing where the system keeps no mark of a download's origin.
func MarkDownloaded(string) {}
