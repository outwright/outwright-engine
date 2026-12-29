// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package storegen

import (
	"math/rand/v2"
	"slices"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// Mail is one generated message as a server holds it, for seeding a real server with the
// mailbox Generate puts in a store.
type Mail struct {
	// Folder is the folder's path: INBOX, Sent, Archive, Projects, Receipts, Drafts, Trash, Junk.
	Folder string
	// MessageID is its Message-ID, angle brackets included; one per message.
	MessageID string
	Date      time.Time
	Seen      bool
	Flagged   bool
	Raw       []byte
}

// Folders is the paths of the folders Mail fills.
func Folders() []string {
	out := make([]string, 0, len(folders))
	for _, f := range folders {
		out = append(out, f.path)
	}
	return out
}

// Messages hands each message of the mailbox o says to each, oldest first, every one with its
// text (BodiesShare and Accounts are not used: one account, everything whole). A mail Generate keeps
// in two folders is given once, in its own folder.
func Messages(o Options, each func(Mail) error) error {
	n := min(max(o.Messages, 0), maxMessages)
	until := o.Until
	if until.IsZero() {
		until = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	}
	g := &generator{rnd: rand.New(rand.NewPCG(uint64(o.Seed), 0x6f757477)), seed: o.Seed, until: until, bodies: 1}
	g.people = g.makePeople(1500)
	owner := model.Address{Name: "Owner 1", Email: "owner1@example.org"}
	all := g.makeMessages(n, []model.AccountID{g.accountID()}, []model.Address{owner})
	slices.SortStableFunc(all, func(a, b message) int { return a.row.Date.Compare(b.row.Date) })
	given := map[string]bool{}
	for _, m := range all {
		id := m.row.MessageIDHeader
		// The second copy of a mail kept in two folders is its Archive copy, without a body.
		if given[id] || m.folder == archive && m.row.EmailID != "" && !m.body {
			continue
		}
		given[id] = true
		if err := each(Mail{Folder: folders[m.folder].path, MessageID: id, Date: m.row.Date,
			Seen: m.row.IsRead, Flagged: m.row.IsFlagged, Raw: raw(m)}); err != nil {
			return err
		}
	}
	return nil
}
