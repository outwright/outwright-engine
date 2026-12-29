// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package diagnostics

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// summaryAreas are the areas the summary tells each account's health in, in its order.
var summaryAreas = []string{"mail", "calendar", "contacts", AreaSend, "fetch_ahead"}

// summaryLines is the export's summary, made only of what the journal holds: per account, who it
// is (its number, fingerprint and provider), then for each area it has entries for whether the
// last one worked, when it last did, its last error and how many failed in a row. An account no
// longer here is left out. Entries are oldest first.
func summaryLines(accounts []model.Account, entries []Entry) []string {
	var lines []string
	for i, a := range accounts {
		lines = append(lines, "account "+itoa(i+1)+" "+fingerprint(a.ID)+" "+string(a.Provider))
		for _, area := range summaryAreas {
			var outcomes []Entry
			for _, e := range entries {
				if e.Account == a.ID && e.Area == area {
					outcomes = append(outcomes, e)
				}
			}
			if len(outcomes) > 0 {
				lines = append(lines, "  "+area+": "+health(outcomes))
			}
		}
	}
	if len(lines) == 0 {
		return []string{"none"}
	}
	return lines
}

// entryLine is one journal entry as an export line; numbers names the accounts still here, any
// other by its fingerprint.
func entryLine(e Entry, numbers map[model.AccountID]int) string {
	who := fingerprint(e.Account)
	if n, ok := numbers[e.Account]; ok {
		who = "account " + itoa(n)
	}
	line := stamp(e.Time)
	switch e.Area {
	case AreaSend:
		line += " send " + who
	case AreaPush:
		line += " push " + who
	default:
		line += " sync " + who + " " + e.Area
	}
	switch {
	case e.Code == "":
		return line + " ok"
	case e.Class != model.FailureNone:
		return line + " " + e.Code + " " + string(e.Class)
	}
	return line + " " + e.Code
}

// areaHealth is how an area of an account stands: its last outcome, when it last worked, its last
// error and how many of its syncs failed in a row up to now.
type areaHealth struct {
	last      Entry
	lastOK    *time.Time
	lastError string
	inARow    int
}

// healthOf is how an area of an account stands from its outcomes, oldest first (at least one).
func healthOf(outcomes []Entry) areaHealth {
	h := areaHealth{last: outcomes[len(outcomes)-1]}
	for i := range outcomes {
		if outcomes[i].Code == "" {
			h.lastOK = &outcomes[i].Time
		}
	}
	h.lastError = h.last.Code
	for i := len(outcomes) - 1; i >= 0 && outcomes[i].Code != ""; i-- {
		// An entry stands for itself and the same failures after it not kept on their own.
		h.inARow += 1 + outcomes[i].Repeats
	}
	return h
}

// health is how an area of an account stands from its outcomes, oldest first, as the summary
// says it.
func health(outcomes []Entry) string {
	h := healthOf(outcomes)
	if h.last.Code == "" {
		return "ok " + stamp(h.last.Time)
	}
	since := "never ok"
	if h.lastOK != nil {
		since = "last ok " + stamp(*h.lastOK)
	}
	return since + ", last error " + h.lastError + ", " + itoa(h.inARow) + " in a row"
}

// fingerprint is the first 8 hex digits of the SHA-256 of the account's id as the app writes it
// (upper case), as the app's report names an account and tells push subscriptions apart.
func fingerprint(id model.AccountID) string {
	sum := sha256.Sum256([]byte(strings.ToUpper(string(id))))
	return hex.EncodeToString(sum[:4])
}

// stamp is a time as the export writes it: RFC 3339 in UTC, to the second.
func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }
