// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"errors"
	"strconv"
	"time"
)

// now is the clock the command line reads a day or a time against.
var now = time.Now

// parseMinutes is a length of time as a person writes it (15m, 1h, 2d, 1w, or minutes alone) in
// minutes, at most four weeks' worth.
func parseMinutes(word string) (string, error) {
	errMinutes := errors.New("write it as 15m, 1h or 2d")
	unit := 1
	number := word
	if n := len(word); n > 0 {
		switch word[n-1] {
		case 'm':
			number = word[:n-1]
		case 'h':
			unit, number = 60, word[:n-1]
		case 'd':
			unit, number = 24*60, word[:n-1]
		case 'w':
			unit, number = 7*24*60, word[:n-1]
		}
	}
	const most = 4 * 7 * 24 * 60
	n, err := strconv.Atoi(number)
	if err != nil || n < 0 || n > most || n*unit > most {
		return "", errMinutes
	}
	return strconv.Itoa(n * unit), nil
}
