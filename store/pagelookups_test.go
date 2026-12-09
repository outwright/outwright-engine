// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// TestGraphLookupsOfAPageMatchOneByOne: a page's Graph ids looked up in one read, and a page's
// messages' Graph ids, answer what one lookup each answers; an id not held is left out.
func TestGraphLookupsOfAPageMatchOneByOne(t *testing.T) {
	f := newFixture(t)
	f.graphFolders()
	var gids []string
	var ids []model.MessageID
	for i := range 5 {
		gid := fmt.Sprintf("G%d", i)
		gids = append(gids, gid)
		ids = append(ids, f.graphMessage(f.inbox.ID, gid, "c", msg{subject: gid}))
	}
	f.graphMessage(f.sent.ID, "S0", "c", msg{subject: "sent"})
	asked := append(append([]string{}, gids...), "S0", "missing")
	got, err := f.s.GraphMessages(ctx, f.inbox.ID, asked)
	f.must(err)
	for _, gid := range asked {
		one, held, err := f.s.GraphMessage(ctx, f.inbox.ID, gid)
		f.must(err)
		if many, ok := got[gid]; ok != held || many != one {
			t.Errorf("%s: in one read %v %v, alone %v %v", gid, many, ok, one, held)
		}
	}
	of, err := f.s.GraphIDsOf(ctx, append(append([]model.MessageID{}, ids...), 99_999))
	f.must(err)
	for _, id := range append(append([]model.MessageID{}, ids...), 99_999) {
		one, held, err := f.s.GraphIDOf(ctx, id)
		f.must(err)
		if many, ok := of[id]; ok != held || many != one {
			t.Errorf("%v: in one read %q %v, alone %q %v", id, many, ok, one, held)
		}
	}
}

// TestNextUIDsGiveARun: a run of uids given at once is the run one at a time would give, and the
// numbering goes on after it.
func TestNextUIDsGiveARun(t *testing.T) {
	f := newFixture(t)
	f.graphFolders()
	f.must(f.s.SetJMAPFolder(ctx, f.sent.ID, "m-sent"))
	for _, c := range []struct {
		folder model.FolderID
		one    func(model.FolderID) (uint32, error)
		run    func(model.FolderID, int) (uint32, error)
		name   string
	}{
		{f.inbox.ID, func(x model.FolderID) (uint32, error) { return f.s.NextGraphUID(ctx, x) },
			func(x model.FolderID, n int) (uint32, error) { return f.s.NextGraphUIDs(ctx, x, n) }, "graph"},
		{f.sent.ID, func(x model.FolderID) (uint32, error) { return f.s.NextJMAPUID(ctx, x) },
			func(x model.FolderID, n int) (uint32, error) { return f.s.NextJMAPUIDs(ctx, x, n) }, "jmap"},
	} {
		first, err := c.one(c.folder)
		f.must(err)
		run, err := c.run(c.folder, 3)
		f.must(err)
		after, err := c.one(c.folder)
		f.must(err)
		if run != first+1 || after != run+3 {
			t.Errorf("%s: %d, then a run from %d, then %d", c.name, first, run, after)
		}
	}
}

// TestNextUIDReadsTheUIDIndex: the highest uid a folder holds is read from its uid index, never
// from every message of the folder.
func TestNextUIDReadsTheUIDIndex(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+highestUID, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if text := strings.Join(plan, "\n"); !strings.Contains(text, "message_folder_uid") {
		t.Errorf("%s:\n%s", highestUID, text)
	}
}
