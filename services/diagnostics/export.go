// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package diagnostics

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail"
)

// journalLines is the most journal entries an export lists: the newest. Its summary is made from
// every entry kept.
const journalLines = 2_000

// Export is the diagnostics report the owner reads before sending it, as the app's: the daemon's
// version and system, how many accounts, each account's sync problem, the summary, the work summed
// per day (what a slowness is read from), then the journal. An account is named only by its number in the report (the owner's order), its
// fingerprint and its provider; a removed one by its fingerprint. Nothing in it is text from a
// server or a message, nor an account's address, name, user or servers: only codes, counts and
// times.
func (j *Journal) Export(ctx context.Context) ([]byte, error) {
	var accounts []model.Account
	if j.cfg.Store != nil {
		list, err := j.cfg.Store.Accounts(ctx)
		if err != nil {
			return nil, err
		}
		accounts = list
	}
	entries, err := j.Entries(ctx, 0, MaxEntries)
	if err != nil {
		return nil, err
	}
	slices.Reverse(entries)
	numbers := make(map[model.AccountID]int, len(accounts))
	for i, a := range accounts {
		if _, ok := numbers[a.ID]; !ok {
			numbers[a.ID] = i + 1
		}
	}
	lines := []string{"Outwright diagnostics", "Version: " + j.cfg.Version, "System: " + j.cfg.System,
		"Accounts: " + itoa(len(accounts)), "", "Sync problems:"}
	problems := 0
	for i, a := range accounts {
		if code := j.problem(a.ID); code != "" {
			lines = append(lines, "account "+itoa(i+1)+": "+code)
			problems++
		}
	}
	if problems == 0 {
		lines = append(lines, "none")
	}
	lines = append(lines, "", "Summary:")
	lines = append(lines, summaryLines(accounts, entries)...)
	if j.cfg.Flush != nil {
		_ = j.cfg.Flush(ctx)
	}
	work, err := j.Work(ctx)
	if err != nil {
		return nil, err
	}
	lines = append(lines, "", "Work:")
	lines = append(lines, workLines(work, numbers)...)
	lines = append(lines, "", "Running:")
	var running []RunningWork
	if j.cfg.Running != nil {
		running = j.cfg.Running()
	}
	if len(running) == 0 {
		lines = append(lines, "none")
	}
	lines = append(lines, runningLines(running, numbers)...)
	lines = append(lines, "", "Journal:")
	for _, e := range entries[max(0, len(entries)-journalLines):] {
		lines = append(lines, entryLine(e, numbers))
	}
	return []byte(strings.Join(lines, "\n") + "\n"), nil
}

// problem is the code of what the account's sync last failed with; "" for none. A failure that
// is not the sync's own is "unknown": its words are never shown.
func (j *Journal) problem(id model.AccountID) string {
	if j.cfg.LastError == nil {
		return ""
	}
	err := j.cfg.LastError(id)
	if err == nil {
		return ""
	}
	var se *mail.SyncError
	if errors.As(err, &se) {
		return asCode(se.Code())
	}
	return unknownCode
}

func itoa(n int) string { return strconv.Itoa(n) }

func i64(n int64) string { return strconv.FormatInt(n, 10) }
