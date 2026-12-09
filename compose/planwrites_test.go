// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"database/sql/driver"
	"math"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/compose/storegen"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// plannedStore is a generated store for the checks of the plans of reads made by writes and by the
// sync, which TestEveryReadPlanIsAPage's read commands do not run.
func plannedStore(t *testing.T) string {
	t.Helper()
	return generatedStore(t, storegen.Options{Seed: 7, Messages: 2500, Accounts: 3, BodiesShare: 0.3})
}

// recordedOf runs do on a harness of a copy of path opened through the recording driver, and
// answers the reads it ran that touch table.
func recordedOf(t *testing.T, path, table string, do func(h *harness)) (*harness, []statement) {
	t.Helper()
	recordedDriverRegistered(t)
	h := readHarnessDriver(t, path, recordedDriver)
	recording.start()
	do(h)
	var out []statement
	for _, s := range recording.stop() {
		if strings.Contains(s.query, table) {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		t.Fatalf("no read of %s was recorded", table)
	}
	return h, out
}

// planChecked fails each statement whose plan is more than a page, without statistics and with
// them, but for the faults tolerated, and answers every plan's lines.
func planChecked(t *testing.T, path string, statements []statement, tolerated ...string) []string {
	t.Helper()
	p := openPlanner(t, path)
	p.withoutStatistics(t)
	faults := p.check(statements, "without statistics")
	p.withStatistics(t)
	faults = append(faults, p.check(statements, "with statistics")...)
	for _, f := range faults {
		if slices.ContainsFunc(tolerated, func(prefix string) bool { return strings.HasPrefix(f.why, prefix) }) {
			continue
		}
		t.Errorf("%s (%s): %s", f.why, f.stats, oneLine(f.query))
	}
	var lines []string
	for _, s := range statements {
		plan, err := p.explain(s)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range plan {
			lines = append(lines, r.detail)
		}
	}
	return lines
}

var searchPendingRe = regexp.MustCompile(`^SEARCH (\S+) USING (?:COVERING )?INDEX (\S+)`)

// A draft deleted takes back its queued send by the changes queued of its kind or of its message,
// not by reading every change the account has queued: a Mark all read queues thousands, and each
// message of a delete of many looks.
func TestQueuedSendsUsesKindIndex(t *testing.T) {
	path := plannedStore(t)
	ctx := context.Background()
	var analysed *planner
	h, statements := recordedOf(t, path, "pending_action", func(h *harness) {
		ids := h.ids(t)
		// The store's statistics kept by its upkeep while nothing was queued: a queue that grew
		// since is planned as if it were empty.
		if err := h.db.RunUpkeep(ctx, store.UpkeepOptions{}); err != nil {
			t.Fatal(err)
		}
		analysed = openPlanner(t, h.path)
		if _, err := h.db.Enqueue(ctx, model.SetFlagged(ids.messages[1], true)); err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.Enqueue(ctx, model.Delete(ids.messages[0])); err != nil {
			t.Fatal(err)
		}
	})
	var sends []statement
	for _, s := range statements {
		// queuedSends' read: the changes' ids with what they are.
		if strings.HasPrefix(s.query, "SELECT id, action FROM pending_action") {
			sends = append(sends, s)
		}
	}
	if len(sends) == 0 {
		t.Fatalf("no read of the queued sends among %d", len(statements))
	}
	lines := planChecked(t, h.path, sends)
	for _, s := range sends {
		plan, err := analysed.explain(s)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range plan {
			lines = append(lines, r.detail)
		}
	}
	for _, line := range lines {
		if !strings.Contains(line, "pending_action") {
			continue
		}
		m := searchPendingRe.FindStringSubmatch(line)
		if m == nil || m[2] != "pending_action_kind" && m[2] != "pending_action_message" {
			t.Errorf("the queued sends are read by %q, not by their kind or message", line)
		}
	}
}

// The bodies to fetch ahead of the folder on screen are found in that folder's own mail, never by
// a walk of the account's or the store's.
func TestBodiesToFetchInSeeksFolder(t *testing.T) {
	path := plannedStore(t)
	ctx := context.Background()
	h, statements := recordedOf(t, path, "message_without_body", func(h *harness) {
		ids := h.ids(t)
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		since := now.AddDate(-1, 0, 0)
		if _, err := h.db.BodiesToFetchIn(ctx, ids.inbox, since, now, 10, 50); err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.CountBodiesToFetchIn(ctx, ids.inbox, since, now, 10); err != nil {
			t.Fatal(err)
		}
	})
	// The twin held elsewhere is looked up per candidate by message_email_id, a row or two each.
	for _, line := range planChecked(t, h.path, statements, "CORRELATED SCALAR SUBQUERY") {
		if strings.HasPrefix(line, "SEARCH t ") && !strings.Contains(line, "message_email_id") {
			t.Errorf("the twin is read by %q", line)
		}
	}
}

// An event deleted (a calendar's sync, a cancelled meeting) finds the invitations naming it by an
// index, not by reading every invitation held: the foreign key's ON DELETE SET NULL looks them up
// as this read does.
func TestDeleteEventSeeksInvitations(t *testing.T) {
	path := plannedStore(t)
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	lookup := statement{query: `SELECT 1 FROM invitation_message WHERE event = ?`,
		args: []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}}
	_ = planChecked(t, path, []statement{lookup})
}

// mail.rows of many ids (the rows an app shows again after a change) reads them in a few statements,
// not two or more for each id.
func TestMailRowsOneQuery(t *testing.T) {
	path := generatedStore(t, storegen.Options{Seed: 7, Messages: 2500, Accounts: 3, BodiesShare: 0.3})
	recordedDriverRegistered(t)
	h := readHarnessDriver(t, path, recordedDriver)
	ctx := context.Background()
	var wire []string
	list, err := h.db.Accounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		folders, err := h.db.Folders(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range folders {
			index, err := h.db.FolderIndexRange(ctx, f.ID, 1, math.MaxUint32, math.MaxInt)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range index {
				if len(wire) < 500 {
					wire = append(wire, id.Wire())
				}
			}
		}
	}
	if len(wire) < 500 {
		t.Fatalf("only %d messages", len(wire))
	}
	recording.start()
	res, err := h.run(ctx, "mail.rows", map[string]string{"ids": strings.Join(wire, ",")}, "")
	ran := recording.runs()
	recording.stop()
	if err != nil {
		t.Fatal(err)
	}
	if got := len(res.Payload.(mailcmd.SearchAnswer).Messages); got != 500 {
		t.Fatalf("%d rows of 500", got)
	}
	if ran > 20 {
		t.Errorf("mail.rows of 500 ids ran %d reads", ran)
	}
}
