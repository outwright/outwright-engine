// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts_test

import (
	"strings"
	"testing"

	contactscmd "github.com/outwright/outwright-engine/commands/contacts"
	"github.com/outwright/outwright-engine/protocol"
)

// conflicted edits Bo's organisation here, has the server change it to "Theirs AB" meanwhile, and
// sends the edit: the server answers 412 and the owner's version is held as a conflict.
func (f *fixture) conflicted(id string) {
	f.t.Helper()
	if _, err := f.run("contacts.update", map[string]string{"id": id, "organization": "Mine AB"}); err != nil {
		f.t.Fatal(err)
	}
	f.carddav.PutCard(card("b", "Bo", "Berg", "ORG:Theirs AB"), "b", f.book)
	f.env.SendChanges(f.t)
}

func (f *fixture) conflicts() []contactscmd.Conflict {
	f.t.Helper()
	return answer[contactscmd.ConflictsAnswer](f, "contacts.conflicts", nil).Conflicts
}

// A contact edit the server's newer card met is listed with both versions; keeping the owner's
// sends it again, and the conflict goes.
func TestAConflictedContactIsListedAndKeptAsTheOwners(t *testing.T) {
	f := newFixture(t)
	f.carddav.PutCard(card("b", "Bo", "Berg"), "b", f.book)
	f.connect()
	id := f.idOf("Bo Berg")
	if got := f.conflicts(); len(got) != 0 {
		t.Fatalf("conflicts before %+v", got)
	}
	f.conflicted(id)
	got := f.conflicts()
	if len(got) != 1 || got[0].ID != id || got[0].Server.Organization != "Theirs AB" || got[0].Mine.Organization != "Mine AB" {
		t.Fatalf("conflicts %+v", got)
	}
	before := len(f.kicks.all())
	if _, err := f.run("contacts.resolve", map[string]string{"id": id, "keep": "mine"}); err != nil {
		t.Fatal(err)
	}
	if got := f.kicks.all(); len(got) != before+1 || got[len(got)-1] != f.account.ID {
		t.Errorf("told %v", got)
	}
	f.env.SendChanges(t)
	if c := f.carddav.Cards(f.book)["b"]; !strings.Contains(c, "Mine AB") {
		t.Errorf("on the server %q", c)
	}
	if got := f.conflicts(); len(got) != 0 {
		t.Errorf("conflicts after %+v", got)
	}
	if _, err := f.run("contacts.resolve", map[string]string{"id": id, "keep": "mine"}); code(err) != contactscmd.CodeNoConflict {
		t.Errorf("resolved twice: %v", err)
	}
}

// Keeping the server's card drops the owner's version: the server's card stays.
func TestAConflictedContactKeptAsTheServersStaysTheServers(t *testing.T) {
	f := newFixture(t)
	f.carddav.PutCard(card("b", "Bo", "Berg"), "b", f.book)
	f.connect()
	id := f.idOf("Bo Berg")
	f.conflicted(id)
	if _, err := f.run("contacts.resolve", map[string]string{"id": id, "keep": "theirs"}); err != nil {
		t.Fatal(err)
	}
	f.env.SendChanges(t)
	if c := f.carddav.Cards(f.book)["b"]; !strings.Contains(c, "Theirs AB") {
		t.Errorf("on the server %q", c)
	}
	if got := f.conflicts(); len(got) != 0 {
		t.Errorf("conflicts after %+v", got)
	}
	if got := answer[contactscmd.ContactAnswer](f, "contacts.get", map[string]string{"id": id}).Contact; got.Organization != "Theirs AB" {
		t.Errorf("shown %+v", got)
	}
	if _, err := f.run("contacts.resolve", map[string]string{"id": "c999", "keep": "theirs"}); code(err) != protocol.CodeNotFound {
		t.Errorf("no such contact: %v", err)
	}
}
