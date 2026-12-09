// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package diagnostics

import (
	"context"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

func attentionIDs(t *testing.T, j *Journal, account model.AccountID) []string {
	t.Helper()
	items, err := j.Attention(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, i := range items {
		out = append(out, i.ID+":"+i.Code)
	}
	return out
}

// What needs attention is the newest mail sync and send: a failure of either, a send refused for
// good, and one to be tried again only while a send tried waits in the queue; a success clears it.
// Each note is told, and another account's notes are not this one's.
func TestAttentionIsTheNewestMailAndSend(t *testing.T) {
	c := &clock{now: start}
	st := openStore(t)
	var noted []model.AccountID
	j := New(Config{Store: st, Now: c.Now, Noted: func(id model.AccountID) { noted = append(noted, id) }})
	a, b := model.AccountID("a1"), model.AccountID("b2")
	if got := attentionIDs(t, j, a); len(got) != 0 {
		t.Fatalf("nothing noted: %v", got)
	}
	j.NoteSync(a, "mail", "imap.net")
	j.NoteSend(a, "smtp.rejected.550", false)
	j.NoteSend(b, "smtp.rejected.550", false)
	if got := attentionIDs(t, j, a); !slices.Equal(got, []string{"mail.failed:imap.net", "send.failed:smtp.rejected.550"}) {
		t.Errorf("attention %v", got)
	}
	c.move(1)
	j.NoteSync(a, "mail", "")
	j.NoteSend(a, "smtp.net", true)
	if got := attentionIDs(t, j, a); len(got) != 0 {
		t.Errorf("attention %v: a send to be tried again with none waiting needs nothing", got)
	}
	j.NoteSend(a, "", false)
	if got := attentionIDs(t, j, a); len(got) != 0 {
		t.Errorf("attention %v after a send went through", got)
	}
	if !slices.Contains(noted, a) || !slices.Contains(noted, b) {
		t.Errorf("noted %v", noted)
	}
	// A journal begun later reads what was noted before from the store.
	again := New(Config{Store: st, Now: c.Now})
	if got := attentionIDs(t, again, b); !slices.Equal(got, []string{"send.failed:smtp.rejected.550"}) {
		t.Errorf("read again %v", got)
	}
}
