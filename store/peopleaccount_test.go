// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// peopleFixture is two accounts, each with an Inbox and a Sent folder.
type peopleFixture struct {
	s          *Store
	a, b       model.AccountID
	inbox, out map[model.AccountID]model.FolderID
	uid        uint32
}

func newPeopleFixture(t *testing.T) *peopleFixture {
	t.Helper()
	ctx := context.Background()
	f := &peopleFixture{s: open(t, t.TempDir()+"/outwright.db"), inbox: map[model.AccountID]model.FolderID{},
		out: map[model.AccountID]model.FolderID{}, uid: 1}
	for i, who := range []string{"a", "b"} {
		acc := makeAccount("Owner "+who, who+"@example.org", i)
		mustOK(t, f.s.SaveAccount(ctx, acc))
		mustOK(t, f.s.ReplaceFolders(ctx, acc.ID, []model.Folder{
			{Account: acc.ID, Path: "INBOX", Name: "INBOX", Kind: model.FolderInbox, UIDValidity: 1, Delimiter: "/"},
			{Account: acc.ID, Path: "Sent", Name: "Sent", Kind: model.FolderSent, UIDValidity: 1, Delimiter: "/"}}))
		folders, err := f.s.Folders(ctx, acc.ID)
		mustOK(t, err)
		for _, fo := range folders {
			if fo.Kind == model.FolderInbox {
				f.inbox[acc.ID] = fo.ID
			} else {
				f.out[acc.ID] = fo.ID
			}
		}
		if i == 0 {
			f.a = acc.ID
		} else {
			f.b = acc.ID
		}
	}
	return f
}

// from puts mail from sender in the account's Inbox; to, mail to recipient in its Sent.
func (f *peopleFixture) from(t *testing.T, account model.AccountID, sender string) model.MessageID {
	t.Helper()
	return f.put(t, f.inbox[account], model.MessageRow{From: model.Address{Email: sender}})
}

func (f *peopleFixture) to(t *testing.T, account model.AccountID, recipient string) model.MessageID {
	t.Helper()
	return f.put(t, f.out[account], model.MessageRow{To: []model.Address{{Email: recipient}}})
}

func (f *peopleFixture) put(t *testing.T, folder model.FolderID, row model.MessageRow) model.MessageID {
	t.Helper()
	row.UID, row.Subject, row.Date = f.uid, "Hi", time.Date(2026, 12, 1, 0, 0, int(f.uid), 0, time.UTC)
	f.uid++
	ids, err := f.s.UpsertMessages(context.Background(), folder, []model.MessageRow{row})
	mustOK(t, err)
	return ids[0]
}

func (f *peopleFixture) people(t *testing.T, account model.AccountID) []string {
	t.Helper()
	found, err := f.s.PeopleOf(context.Background(), account, 50)
	mustOK(t, err)
	var out []string
	for _, p := range found {
		out = append(out, p.Address.Email)
	}
	slices.Sort(out)
	return out
}
