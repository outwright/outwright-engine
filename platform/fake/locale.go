// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fake

// Locale is a locale set by the test, in BCP 47.
type Locale struct {
	Tag string
}

// Locale is the tag set.
func (l Locale) Locale() string { return l.Tag }
