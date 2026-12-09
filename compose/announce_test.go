// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
)

// refresh brings the account in step now, as a pull to refresh does.
func (r *rig) refresh(t *testing.T) {
	t.Helper()
	if _, err := r.client.Run(context.Background(), protocol.CommandRequest{Command: "sync.refresh"}, nil); err != nil {
		t.Fatal(err)
	}
}

// inboxSynced waits until a message already in the Inbox is in the store: the Inbox has been
// synced once, as notifications are switched on only for an account whose Inbox is known (else the
// mark starts again at the first sync).
func (r *rig) inboxSynced(t *testing.T) {
	t.Helper()
	r.imap.Deliver([]byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: Earlier\r\nMessage-ID: <earlier@example.org>\r\n"+
		"Date: Fri, 20 Nov 2026 09:00:00 +0000\r\n\r\nHello\r\n"), "INBOX")
	wait.Until(t, "the Inbox synced", func() bool {
		r.refresh(t)
		end, err := r.client.Run(context.Background(), protocol.CommandRequest{Command: "mail.search",
			Params: map[string]string{"query": "folder:inbox"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var page struct {
			Messages []json.RawMessage `json:"messages"`
		}
		return json.Unmarshal(end.Payload, &page) == nil && len(page.Messages) > 0
	})
}

// An engine whose platform announces new mail (the Mac's daemon) shows new Inbox mail of an
// account with notifications on by itself, once, with no app asking.
func TestTheEngineAnnouncesNewMail(t *testing.T) {
	shows := &fake.Announcer{}
	r := startEngineWith(t, &fake.Alert{Allow: true}, func(o *compose.Options) { o.Platform.Announce = shows })
	r.inboxSynced(t)
	key := fmt.Sprintf("notifications.%s", r.account.ID)
	if _, err := r.client.Settings(context.Background(),
		protocol.SettingsRequest{Operation: protocol.SettingsSet, Key: key, Value: json.RawMessage("true")}); err != nil {
		t.Fatal(err)
	}
	r.imap.Deliver([]byte("From: Bo Ek <bo@example.org>\r\nTo: jk@example.org\r\nSubject: Lunch\r\nMessage-ID: <lunch@example.org>\r\n"+
		"Date: "+time.Now().UTC().Format(time.RFC1123Z)+"\r\n\r\nHello\r\n"), "INBOX")
	r.refresh(t)
	wait.Until(t, "the new mail shown", func() bool { return len(shows.Shown()) > 0 })
	shown := shows.Shown()
	if len(shown) != 1 || len(shown[0]) != 1 || shown[0][0].Title != "Bo Ek" || shown[0][0].Body != "Lunch" {
		t.Fatalf("shown %+v", shown)
	}
	// What was shown is never shown again: the next new mail, shown after it through the same
	// announcer, is shown alone.
	r.refresh(t)
	r.imap.Deliver([]byte("From: Cy Ek <cy@example.org>\r\nTo: jk@example.org\r\nSubject: Dinner\r\nMessage-ID: <dinner@example.org>\r\n"+
		"Date: "+time.Now().UTC().Format(time.RFC1123Z)+"\r\n\r\nHello\r\n"), "INBOX")
	r.refresh(t)
	wait.Until(t, "the next new mail shown", func() bool { return len(shows.Shown()) > 1 })
	if again := shows.Shown(); len(again) != 2 || len(again[1]) != 1 || again[1][0].Body != "Dinner" {
		t.Fatalf("announced again: %+v", again)
	}
}
