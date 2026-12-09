// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"errors"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/client/dates"
)

// defaultSinceDays is how far back the mail is listed when --since is not given.
const defaultSinceDays = 7

// takeSince takes --since <day or time> (or all) out of the words: the moment the mail is listed
// from, the start of the day a week ago when it is not given, zero for all.
func takeSince(args []string) ([]string, time.Time, error) {
	y, m, d := now().Date()
	since := time.Date(y, m, d, 0, 0, 0, 0, time.Local).AddDate(0, 0, -defaultSinceDays)
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		value, ok := "", false
		switch a := args[i]; {
		case a == "--since":
			if i+1 == len(args) {
				return nil, time.Time{}, errors.New("--since needs a day, a time or all: --since monday")
			}
			i++
			value, ok = args[i], true
		case strings.HasPrefix(a, "--since="):
			value, ok = strings.TrimPrefix(a, "--since="), true
		default:
			rest = append(rest, a)
		}
		if !ok {
			continue
		}
		if strings.EqualFold(value, "all") {
			since = time.Time{}
			continue
		}
		wall, err := dates.Parse(value, now())
		if err != nil {
			return nil, time.Time{}, errors.New("--since: " + err.Error())
		}
		if since, err = wallTime(wall); err != nil {
			return nil, time.Time{}, errors.New("--since: " + err.Error())
		}
	}
	return rest, since, nil
}

// filterFlags are the mail list's filters as flags of their own: --unread for --filter unread.
var filterFlags = map[string]string{"--unread": "unread", "--flagged": "flagged", "--attachments": "attachments"}

// takeFilterFlags turns --unread, --flagged or --attachments into the list's --filter; more than
// one filter is refused.
func takeFilterFlags(args []string) ([]string, error) {
	out := make([]string, 0, len(args)+1)
	filters := 0
	for _, a := range args {
		if a == "--filter" || strings.HasPrefix(a, "--filter=") {
			filters++
		}
		if filter, ok := filterFlags[a]; ok {
			filters++
			out = append(out, "--filter", filter)
			continue
		}
		out = append(out, a)
	}
	if filters > 1 {
		return nil, errors.New("one of --unread, --flagged and --attachments at a time")
	}
	return out, nil
}
