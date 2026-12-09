// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// While SMTP takes a message, the queue holds no IMAP connection.
func TestSendHoldsNoIMAPDuringSMTP(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	data := draftData(t, "")
	serverDraft := h.imap.Deliver(data, "Drafts", `\Draft`, `\Seen`)
	s := h.synced()
	id := h.localDraft(serverDraft, data, "draft1@example.org")
	h.enqueue(model.Send(id))
	var mu sync.Mutex
	held := -1
	h.smtp.OnMailFrom(func() {
		b := s.brokerNow()
		b.mu.Lock()
		defer b.mu.Unlock()
		mu.Lock()
		defer mu.Unlock()
		held = b.ownerOut
	})
	must(t, s.RunActions(ctx()))
	mu.Lock()
	defer mu.Unlock()
	if held != 0 {
		t.Errorf("the queue held %d IMAP connections while SMTP took the message", held)
	}
	if len(h.smtp.Received()) != 1 || len(h.imap.Messages("Sent")) != 1 {
		t.Errorf("sent %d, filed %d", len(h.smtp.Received()), len(h.imap.Messages("Sent")))
	}
}

// A mark-read queued while a large copy is being filed in Sent reaches the server before the
// upload ends.
func TestQueueBorrowsPerChange(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("to read"), "INBOX")
	data := draftData(t, "")
	serverDraft := h.imap.Deliver(data, "Drafts", `\Draft`, `\Seen`)
	s := h.synced()
	id := h.localDraft(serverDraft, data, "draft1@example.org")
	unread := h.rows(model.FolderInbox)[0].ID
	h.imap.HoldAppends()
	h.enqueue(model.Send(id))
	done := make(chan error, 1)
	go func() { done <- s.RunActions(ctx()) }()
	wait.Until(t, "the copy for Sent never went up", func() bool {
		return slices.ContainsFunc(h.imap.ServedCommands(), func(c string) bool { return strings.Contains(c, " APPEND ") })
	})
	h.enqueue(model.SetRead(unread, true))
	defer h.imap.ReleaseAppends() // the upload goes on should the wait run out
	wait.Until(t, "the mark-read to reach the server while the upload is held", func() bool {
		m := h.imap.Messages("INBOX")
		return len(m) == 1 && slices.Contains(m[0].Flags, `\Seen`)
	})
	h.imap.ReleaseAppends()
	must(t, <-done)
	if len(h.imap.Messages("Sent")) != 1 || len(h.pending()) != 0 {
		t.Errorf("filed %d, pending %d", len(h.imap.Messages("Sent")), len(h.pending()))
	}
}
