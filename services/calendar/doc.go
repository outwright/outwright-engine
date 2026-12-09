// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package calendar holds the calendar's rules: between the iCalendar objects the DAV adapter
// reads and the series the model keeps, what a calendar object says and the owner's edits
// written into it. An edit rewrites only the properties the app shows and keeps every other
// component, property and parameter as it came. It is the port of the calendar parts of
// Sources/OutwrightSync.
package calendar
