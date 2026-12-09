// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build perf

package compose

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

const (
	// largeFolder is how many messages the folder synced holds, on the server and here.
	largeFolder = 200_000
	// goneEvery: every goneEvery'th message is marked \Deleted on the server, so the sync removes it.
	goneEvery = 100
	// readEvery: every readEvery'th message is read on the server and not here, so the sync marks it.
	readEvery = 10
	// threadOf is how many messages, one after the other, make a thread.
	threadOf = 10
	// senders is how many people the mail comes from.
	senders = 1500
)

// TestALargeFolderSyncs times a sync of a folder of largeFolder messages in threads of threadOf,
// every one held here, against a server with no extensions (no CONDSTORE or QRESYNC: the full
// reconcile) where some were deleted and some read, and reads the peak heap it takes beyond what
// was in use before it.
func TestALargeFolderSyncs(t *testing.T) {
	ctx := context.Background()
	srv := imapserver.Start(t, imapserver.Options{})
	srv.OfferNoCondstore()
	srv.SetUIDValidity("INBOX", 7)
	// As a mailbox is: each message on a date of its own, three years back and older (outside the
	// sync window), from one of senders people.
	old := time.Date(2023, 3, 1, 9, 0, 0, 0, time.UTC)
	dateOf := func(i int) time.Time { return old.Add(-time.Duration(i) * 8 * time.Minute) }
	senderOf := func(i int) string { return fmt.Sprintf("p%d@example.org", i%senders) }
	for i := range largeFolder {
		var flags []string
		if (i+1)%goneEvery == 0 {
			flags = []string{`\Deleted`}
		} else if (i+1)%readEvery == 0 {
			flags = []string{`\Seen`}
		}
		body := fmt.Sprintf("From: %s\r\nTo: b@example.org\r\nSubject: m %d\r\nDate: %s\r\nMessage-ID: <m%d@example.org>\r\n\r\nx\r\n",
			senderOf(i), i, dateOf(i).Format(time.RFC1123Z), i)
		srv.Deliver([]byte(body), "INBOX", flags...)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "engine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	plain := string(lineconn.PlainLoopbackOnly)
	account := model.NewAccount(model.NewAccountID(), imapserver.User,
		model.Endpoint{Host: srv.Host(), Port: srv.Port(), Security: plain},
		model.Endpoint{Host: "127.0.0.1", Port: 1, Security: plain})
	if err := st.SaveAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	secrets := &fake.Secrets{}
	if err := secrets.Set(accounts.PasswordKey(account.ID), model.NewSecret(imapserver.Password)); err != nil {
		t.Fatal(err)
	}
	service := &accounts.Service{Store: st, Secrets: secrets, Providers: accounts.NewRegistry(accounts.Standard{})}
	s := mail.NewSyncer(mail.Config{Account: account, Store: st, Accounts: service})
	t.Cleanup(s.Retire)
	if err := s.SyncFolders(ctx); err != nil {
		t.Fatal(err)
	}
	inbox, err := s.Inbox(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetFolderState(ctx, inbox.ID, 7, 0); err != nil {
		t.Fatal(err)
	}
	rows := make([]model.MessageRow, 0, 500)
	for uid := uint32(1); uid <= largeFolder; uid++ {
		rows = append(rows, model.MessageRow{UID: uid, Subject: fmt.Sprintf("m %d", uid-1), Date: dateOf(int(uid - 1)),
			Thread: model.ThreadID(fmt.Sprintf("<t%d@example.org>", (uid-1)/threadOf)),
			From:   model.Address{Email: senderOf(int(uid - 1))}, MessageIDHeader: fmt.Sprintf("<m%d@example.org>", uid-1)})
		if len(rows) == cap(rows) || uid == largeFolder {
			if _, err := st.UpsertMessages(ctx, inbox.ID, rows); err != nil {
				t.Fatal(err)
			}
			rows = rows[:0]
		}
	}

	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	peak := base.HeapInuse
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				peak = max(peak, m.HeapInuse)
			}
		}
	})
	start := time.Now()
	err = s.SyncFolder(ctx, inbox.ID)
	took := time.Since(start)
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	held, err := st.HeldIn(ctx, []model.FolderID{inbox.ID})
	if err != nil {
		t.Fatal(err)
	}
	if want := largeFolder - largeFolder/goneEvery; held != want {
		t.Errorf("held %d after the sync, want %d", held, want)
	}
	unread, err := st.UnreadCountIn(ctx, inbox.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := largeFolder - largeFolder/goneEvery - (largeFolder/readEvery - largeFolder/goneEvery); unread != want {
		t.Errorf("%d unread after the sync, want %d", unread, want)
	}
	t.Logf("sync of a %d-message folder (full reconcile, %d deleted, %d read): %s, peak heap %.1f MB above %.1f MB",
		largeFolder, largeFolder/goneEvery, largeFolder/readEvery-largeFolder/goneEvery, took.Round(time.Millisecond), float64(peak-base.HeapInuse)/(1<<20), float64(base.HeapInuse)/(1<<20))
}
