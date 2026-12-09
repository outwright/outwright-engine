// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"fmt"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/model"
)

// jmapChanged is 7 Emails held in the Inbox, then 3 of them destroyed in different pages of two
// and one read, by another app; it answers the syncer and the subjects left.
func jmapChanged(t *testing.T, j *jmapMail) (*JMAPSyncer, []string) {
	t.Helper()
	var ids, subjects []string
	for i := range 7 {
		subjects = append(subjects, fmt.Sprintf("m%d", i))
		ids = append(ids, j.deliver("Inbox", msg{subject: subjects[i]}.bytes()))
	}
	s := j.synced()
	if _, err := j.other().SetEmails(ctx(), map[string]jmap.EmailUpdate{ids[4]: {Keywords: map[string]bool{"$seen": true}}},
		[]string{ids[0], ids[3], ids[6]}); err != nil {
		t.Fatal(err)
	}
	return s, []string{subjects[1], subjects[2], subjects[4], subjects[5]}
}

// checkLanded fails unless the Inbox holds exactly left, m4 read.
func checkLanded(t *testing.T, j *jmapMail, left []string) {
	t.Helper()
	if got := sortedSubjects(j.rows(model.FolderInbox)); !slices.Equal(got, left) {
		t.Errorf("held %v, want %v", got, left)
	}
	if !j.row(model.FolderInbox, "m4").IsRead {
		t.Error("m4 not read")
	}
}

// TestJMAPWindowInPages: a folder asked for again in full (the server could not tell what changed)
// is compared a page of held Emails at a time, and the changes in several pages all land.
func TestJMAPWindowInPages(t *testing.T) {
	smallIndexPages(t)
	j := newJMAPMail(t)
	s, left := jmapChanged(t, j)
	var pages []int
	s.heldRead = func(n int) { pages = append(pages, n) }
	j.srv.ForgetStates()
	must(t, s.SyncFolder(ctx(), j.folder(model.FolderInbox).ID))
	checkLanded(t, j, left)
	if len(pages) < 4 || slices.Max(pages) > indexPage {
		t.Errorf("held read in pages of %v", pages)
	}
}

// TestJMAPChangesLookUpOnlyTheirIDs: a round of changes looks up only the Emails it names, never
// reading the folder held.
func TestJMAPChangesLookUpOnlyTheirIDs(t *testing.T) {
	smallIndexPages(t)
	j := newJMAPMail(t)
	s, left := jmapChanged(t, j)
	read := 0
	s.heldRead = func(n int) { read += n }
	must(t, s.SyncFolder(ctx(), j.folder(model.FolderInbox).ID))
	checkLanded(t, j, left)
	if read != 0 {
		t.Errorf("read %d held for a round of changes", read)
	}
}
