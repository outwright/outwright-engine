// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package storegen_test

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/compose/storegen"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// countingSealer seals by prefixing, and counts what it sealed.
type countingSealer struct{ sealed *atomic.Int64 }

func (x countingSealer) Seal(_ int64, plain []byte) ([]byte, error) {
	x.sealed.Add(1)
	return append([]byte("sealed:"), plain...), nil
}

func (x countingSealer) Open(_ int64, sealed []byte) ([]byte, bool) {
	plain, ok := strings.CutPrefix(string(sealed), "sealed:")
	return []byte(plain), ok
}

func (countingSealer) Words(store.WordField, string) [][]byte { return nil }
func (countingSealer) Indexes() bool                          { return false }

// generated is one store made by Generate, read back: each folder's messages (by account and
// path), in uid order.
type generated struct {
	folders map[string][]model.MessageRow
	kinds   map[string]model.FolderKind
	sealed  int64
	ids     []model.MessageID
	db      *store.Store
}

func generate(t *testing.T, o storegen.Options) generated {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var sealed atomic.Int64
	db.SetSealer(countingSealer{sealed: &sealed})
	if err := storegen.Generate(ctx, db, o); err != nil {
		t.Fatal(err)
	}
	g := generated{folders: map[string][]model.MessageRow{}, kinds: map[string]model.FolderKind{}, db: db}
	accounts, err := db.Accounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range accounts {
		folders, err := db.Folders(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range folders {
			key := a.Email + "/" + f.Path
			g.kinds[key] = f.Kind
			index, err := db.FolderIndexRange(ctx, f.ID, 1, math.MaxUint32, math.MaxInt)
			if err != nil {
				t.Fatal(err)
			}
			uids := make([]uint32, 0, len(index))
			for uid := range index {
				uids = append(uids, uid)
			}
			slices.Sort(uids)
			for _, uid := range uids {
				m, err := db.Message(ctx, index[uid])
				if err != nil {
					t.Fatal(err)
				}
				g.folders[key] = append(g.folders[key], m)
				g.ids = append(g.ids, m.ID)
			}
		}
	}
	g.sealed = sealed.Load()
	return g
}

// shape is what makes two generated stores the same mail: a message's place and what it shows.
func shape(m model.MessageRow) string {
	return fmt.Sprintf("%d|%s|%s|%s|%d|%s|%t|%t|%t|%t", m.UID, m.Thread, m.From.Email, m.Subject, m.Date.UnixNano(),
		m.InboxClass, m.IsRead, m.IsFlagged, m.HasAttachment, m.HasBody)
}

// The synthetic store the plan and perf tests read: the same mail for the same seed, the folders,
// threads, bodies and sealed rows the tests rely on, and the mailbox the e2e servers are given.
func TestTheGeneratedStoreIsStable(t *testing.T) {
	o := storegen.Options{Seed: 7, Messages: 300, Accounts: 3, BodiesShare: 0.3}
	first := generate(t, o)

	if !t.Run("two runs of one seed give the same mail", func(t *testing.T) {
		second := generate(t, o)
		if len(first.folders) != len(second.folders) {
			t.Fatalf("folders: %d and %d", len(first.folders), len(second.folders))
		}
		for key, list := range first.folders {
			other := second.folders[key]
			if len(list) != len(other) {
				t.Fatalf("%s: %d and %d messages", key, len(list), len(other))
			}
			for i := range list {
				if shape(list[i]) != shape(other[i]) {
					t.Fatalf("%s: message %d differs:\n%s\n%s", key, i, shape(list[i]), shape(other[i]))
				}
			}
		}
	}) {
		return
	}

	if !t.Run("each account has its folders, every address is at example.org, bodies are about the share asked, threads mix Focused and Other", func(t *testing.T) {
		// Inbox, Sent, Archive, two folders more, Drafts, Trash and Junk, per account.
		perAccount := map[string]map[model.FolderKind]int{}
		for key, kind := range first.kinds {
			account, _, _ := strings.Cut(key, "/")
			if perAccount[account] == nil {
				perAccount[account] = map[model.FolderKind]int{}
			}
			perAccount[account][kind]++
		}
		if len(first.kinds) != 3*8 || len(perAccount) != 3 {
			t.Errorf("%d folders of %d accounts, want 24 of 3", len(first.kinds), len(perAccount))
		}
		for account, kinds := range perAccount {
			if kinds[model.FolderInbox] != 1 || kinds[model.FolderSent] != 1 || kinds[model.FolderArchive] != 1 || kinds[model.FolderOther] != 2 ||
				kinds[model.FolderDrafts] != 1 || kinds[model.FolderTrash] != 1 || kinds[model.FolderJunk] != 1 {
				t.Errorf("%s: folders %v", account, kinds)
			}
		}
		threads := map[model.ThreadID][]model.MessageRow{}
		total, bodies := 0, 0
		for key, list := range first.folders {
			if !strings.HasSuffix(strings.SplitN(key, "/", 2)[0], "@example.org") {
				t.Errorf("account %s is not at example.org", key)
			}
			for _, m := range list {
				total++
				if m.HasBody {
					bodies++
				}
				for _, a := range append(append([]model.Address{m.From}, m.To...), m.Cc...) {
					if !strings.HasSuffix(a.Email, "@example.org") {
						t.Fatalf("address %q is not at example.org", a.Email)
					}
				}
				threads[m.Thread] = append(threads[m.Thread], m)
			}
		}
		// The copies in two folders are counted twice; every message is there at least once.
		if total < o.Messages {
			t.Errorf("%d messages, want at least %d", total, o.Messages)
		}
		if share := float64(bodies) / float64(total); share < 0.15 || share > 0.5 {
			t.Errorf("%.2f of the messages have a body, want about 0.3", share)
		}
		longest, mixed := 0, 0
		for _, list := range threads {
			longest = max(longest, len(list))
			classes := map[model.InboxClass]bool{}
			for _, m := range list {
				classes[m.InboxClass] = true
			}
			if len(classes) > 1 {
				mixed++
			}
		}
		if longest < 3 || longest > 40*2 {
			t.Errorf("the longest thread has %d messages, want threads of 1 to 40 (copies counted)", longest)
		}
		if mixed == 0 {
			t.Error("no thread mixes Focused and Other")
		}
	}) {
		return
	}

	if !t.Run("some mail is kept in two folders as one mail, and some is sealed", func(t *testing.T) {
		one, err := first.db.OneCopyEach(context.Background(), first.ids)
		if err != nil {
			t.Fatal(err)
		}
		if len(one) >= len(first.ids) {
			t.Errorf("no mail is kept in two folders: %d of %d", len(one), len(first.ids))
		}
		if first.sealed == 0 {
			t.Error("nothing was sealed")
		}
	}) {
		return
	}

	t.Run("the mailbox for a server has every message whole, each Message-ID once, the same for the same seed", func(t *testing.T) {
		collect := func() []storegen.Mail {
			var out []storegen.Mail
			if err := storegen.Messages(storegen.Options{Seed: 7, Messages: 100}, func(m storegen.Mail) error { out = append(out, m); return nil }); err != nil {
				t.Fatal(err)
			}
			return out
		}
		a, again := collect(), collect()
		if len(a) < 80 || len(a) != len(again) {
			t.Fatalf("%d messages, then %d", len(a), len(again))
		}
		ids := map[string]bool{}
		for i, m := range a {
			if ids[m.MessageID] {
				t.Fatalf("%s given twice", m.MessageID)
			}
			ids[m.MessageID] = true
			if !bytes.Contains(m.Raw, []byte("Message-ID: "+m.MessageID)) || !bytes.Contains(m.Raw, []byte("\r\n\r\n")) {
				t.Fatalf("message %d is not whole: %q", i, m.Raw[:min(len(m.Raw), 200)])
			}
			if m.MessageID != again[i].MessageID || m.Folder != again[i].Folder {
				t.Fatal("another mailbox for the same seed")
			}
		}
	})
}
