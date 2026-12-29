// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

func rawOf(word string) []byte {
	return []byte("From: bo@example.org\r\nSubject: Hej\r\n\r\n" + word + "\r\n")
}
