// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

// What mail is kept here: how far back each folder is kept in step, and how the bodies of that
// mail are fetched ahead of being opened. The owner's settings; these are their defaults and bounds.
const (
	DefaultSyncWindowDays      = 90
	DefaultFetchAheadMessageMB = 10
	DefaultFetchAheadTotalMB   = 2048
	MaxSyncWindowDays          = 3650
	// MaxFetchAheadMessageMB is the largest message read at all (the IMAP and Graph limit).
	MaxFetchAheadMessageMB = 64
	MaxFetchAheadTotalMB   = 1 << 20
)

// FetchAhead is how the bodies of the window's mail are fetched ahead: at all, on a metered
// connection too, the largest message fetched ahead and what the bodies held may come to (MB).
type FetchAhead struct {
	On, OnMetered      bool
	MessageMB, TotalMB int
}
