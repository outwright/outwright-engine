// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/compose/storegen"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/davsync"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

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

// openPagedHarness is openHarness (the shipped build's sealer) on the store at path with the store's
// options given: its pages small, so a few messages cross the line.
func openPagedHarness(t testing.TB, path, drv string, o store.OpenOptions) *harness {
	t.Helper()
	db, err := store.OpenDriverWith(path, drv, o)
	if err != nil {
		t.Fatal(err)
	}
	db.SetSealer(testSealer{})
	accts := &accounts.Service{Store: db, Secrets: &fake.Secrets{}, Providers: accounts.NewRegistry(accounts.Standard{})}
	locks := &accounts.Locks{}
	dav := davsync.New(davsync.Config{Store: db, Accounts: accts, Locks: locks, Notifier: &fake.Notifier{}})
	coordinator := mail.NewCoordinator(mail.CoordinatorConfig{Store: db, Accounts: accts, Locks: locks, Companion: dav,
		ActionDelay: time.Hour, PollInterval: time.Hour, ClockInterval: time.Hour, Protections: mail.NewProtections()})
	var once sync.Once
	h := &harness{db: db, path: path,
		registry: Registry(filepath.Join(t.TempDir(), "home"), "open", accts, coordinator, dav, nil, nil, nil),
		close: func() {
			once.Do(func() {
				coordinator.Stop()
				_ = dav.PauseReminders(context.Background())
				_ = db.Close()
			})
		}}
	t.Cleanup(h.close)
	return h
}

// The reads a write, a sync or a screen makes of a generated store, by their plans: a read is
// bounded by an index, never a walk of the account's or the store's mail, and a change to many
// messages reads a page before it answers.
func TestTheReadsOfWritesAndScreensArePages(t *testing.T) {
	path := generatedStore(t, storegen.Options{Seed: 7, Messages: 60, Accounts: 3, BodiesShare: 0.3})
	recordedDriverRegistered(t)

	if !t.Run("a draft deleted takes back its queued send by the changes of its kind or message, never by reading every change queued", func(t *testing.T) {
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
	}) {
		return
	}

	if !t.Run("the bodies to fetch ahead of the folder on screen are found in that folder's own mail", func(t *testing.T) {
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
	}) {
		return
	}

	if !t.Run("a deleted event finds the invitations naming it by an index", func(t *testing.T) {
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
	}) {
		return
	}

	if !t.Run("mail.rows of many ids reads them in a few statements, not two or more for each", func(t *testing.T) {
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
					if len(wire) < 40 {
						wire = append(wire, id.Wire())
					}
				}
			}
		}
		if len(wire) < 40 {
			t.Fatalf("only %d messages", len(wire))
		}
		recording.start()
		res, err := h.run(ctx, "mail.rows", map[string]string{"ids": strings.Join(wire, ",")}, "")
		ran := recording.runs()
		recording.stop()
		if err != nil {
			t.Fatal(err)
		}
		if got := len(res.Payload.(mailcmd.SearchAnswer).Messages); got != 40 {
			t.Fatalf("%d rows of 40", got)
		}
		if ran > 20 {
			t.Errorf("mail.rows of 40 ids ran %d reads", ran)
		}
	}) {
		return
	}

	if !t.Run("mail.files lists the files of the mail it looks in from the attachments the sync listed, reading no body", func(t *testing.T) {
		recordedDriverRegistered(t)
		h := readHarnessDriver(t, path, recordedDriver)
		recording.start()
		res, err := h.run(context.Background(), "mail.files", map[string]string{"query": ""}, "")
		statements := recording.stop()
		if err != nil {
			t.Fatal(err)
		}
		files := res.Payload.(mailcmd.FilesAnswer).Files
		if len(files) == 0 {
			t.Fatal("no file listed")
		}
		for _, f := range files {
			if f.Name != "notes.txt" || f.Size == 0 {
				t.Errorf("the file %+v", f)
			}
		}
		for _, s := range statements {
			if strings.Contains(s.query, "message_body") {
				t.Errorf("%s read a body: %s", s.method, oneLine(s.query))
			}
		}
	}) {
		return
	}

	t.Run("a change to many messages answers once the page the owner sees is written, whatever mail it reaches", func(t *testing.T) {
		path = copyStore(t, path)
		// Every message unread, so the Inboxes hold more unread mail than a page.
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`UPDATE message SET is_read = 0`); err != nil {
			t.Fatal(err)
		}
		var sender string
		if err := raw.QueryRow(`SELECT from_key FROM message GROUP BY from_key ORDER BY COUNT(*) DESC LIMIT 1`).Scan(&sender); err != nil {
			t.Fatal(err)
		}
		var most int
		if err := raw.QueryRow(`SELECT COUNT(*) FROM message WHERE from_key = ?`, sender).Scan(&most); err != nil {
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		if most <= 3 {
			t.Fatalf("the busiest sender has %d messages, not more than a page", most)
		}
		h := openPagedHarness(t, path, recordedDriver, store.OpenOptions{FirstPage: 3})
		ids := h.ids(t)

		for _, c := range []struct {
			name   string
			params map[string]string
		}{
			{"mail.focus", map[string]string{"sender": sender, "to": "other"}},
			{"mail.focus", map[string]string{"sender": sender, "to": "focused"}},
			{"mail.mark_all_read", map[string]string{"folder": ids.inbox.Wire()}},
			{"mail.mark_all_read", map[string]string{}},
		} {
			counting.start()
			_, err := h.run(wait.Context(t), c.name, c.params, "")
			rows, query := counting.stop()
			if err != nil {
				t.Fatalf("%s %v: %v", c.name, c.params, err)
			}
			if rows > 3+1 {
				t.Errorf("%s %v read %d rows in one statement before it answered: %s", c.name, c.params, rows, oneLine(query))
			}
		}
	})
}
