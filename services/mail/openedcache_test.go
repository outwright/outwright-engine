// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
)

// Saving a protected message's files one after another opens (decrypts) it once, not once a file:
// a large encrypted message takes long to open.
func TestAttachmentReusesTheOpenedMessage(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	fake := newFake(t)
	fake.inner = innerMessage(t, "Budget", "Quarterly numbers", []mime.Attachment{
		{Filename: "a.pdf", MIMEType: "application/pdf", Data: []byte("first file")},
		{Filename: "b.pdf", MIMEType: "application/pdf", Data: []byte("second file")},
	})
	ps := protections(fake)
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(ps, id, encryptedMime("..."))
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Protections = ps })
	opened, err := c.Open(ctx(), id)
	must(t, err)
	if len(opened.Parts) != 2 {
		t.Fatalf("parts %+v", opened.Parts)
	}
	before := len(fake.toldAccounts())
	for i := range 20 {
		part, data, err := c.Attachment(ctx(), id, i%2)
		must(t, err)
		if want := []string{"first file", "second file"}[i%2]; string(data) != want || part.Name != []string{"a.pdf", "b.pdf"}[i%2] {
			t.Fatalf("attachment %d: %s %q", i%2, part.Name, data)
		}
	}
	if opens := len(fake.toldAccounts()) - before; opens != 0 {
		t.Errorf("twenty files after an open opened the message %d more times", opens)
	}
}

// A message read whole is let go of once its time is up, at the next read of any message: the
// decrypted mail is not held on for as long as nothing pushes it out.
func TestTheOpenedCacheLetsGoOfWhatIsOutOfTime(t *testing.T) {
	t.Parallel()
	var k openedCache
	k.put(1, "a", []byte("first"), wholeRead{}, 0, fixedNow)
	k.put(2, "a", []byte("second"), wholeRead{}, 0, fixedNow.Add(openedFor+time.Second))
	if len(k.entries) != 1 || k.entries[0].id != 2 {
		t.Errorf("after a put, kept %d", len(k.entries))
	}
	k.get(3, "a", []byte("third"), 0, fixedNow.Add(2*openedFor+2*time.Second))
	if len(k.entries) != 0 {
		t.Errorf("after a get, kept %d", len(k.entries))
	}
}

// A removed account's mail read whole is let go of when the coordinator hears the accounts
// changed; the other accounts' stays.
func TestARemovedAccountsOpenedMailIsLetGoOf(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	c, _ := h.coordinator()
	c.opened.put(1, h.account.ID, []byte("raw"), wholeRead{}, 0, fixedNow)
	c.opened.put(2, "other", []byte("raw"), wholeRead{}, 0, fixedNow)
	_ = c.current(ctx())
	must(t, h.store.RemoveAccount(ctx(), h.account.ID))
	must(t, c.AccountsChanged(ctx()))
	if _, ok := c.opened.get(1, h.account.ID, []byte("raw"), 0, fixedNow); ok {
		t.Error("the removed account's message is still kept")
	}
	if _, ok := c.opened.get(2, "other", []byte("raw"), 0, fixedNow); !ok {
		t.Error("another account's message was let go of")
	}
}

// A change of the protections' keys or settings opens a message again at its next read: one
// opened before its signer's key was imported shows what the key now says.
func TestAProtectionChangeOpensTheMessageAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	fake := newFake(t)
	ps := protections(fake)
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(ps, id, encryptedMime("..."))
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Protections = ps })
	_, err := c.Open(ctx(), id)
	must(t, err)
	before := len(fake.toldAccounts())
	c.ProtectionsChanged()
	_, err = c.Open(ctx(), id)
	must(t, err)
	if opens := len(fake.toldAccounts()) - before; opens != 1 {
		t.Errorf("opened %d times after the change", opens)
	}
}

// A key learned from mail that arrives opens a message read whole again at its next read: one
// opened before its sender's key came shows what the key now says.
func TestALearnedKeyOpensTheMessageAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "Key", id: "k@example.org"}.bytes(), "INBOX")
	h.synced()
	arrived := h.rows(model.FolderInbox)[0].ID
	fake := newFake(t)
	ps := protections(fake)
	id := h.upsertInbox(h.inboxRow(9, "...", "t1", false))
	h.keepBody(ps, id, encryptedMime("..."))
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Protections = ps })
	_, err := c.Open(ctx(), id)
	must(t, err)

	fake.teaches = true
	must(t, h.syncerWith(ps).FetchBody(ctx(), arrived))
	if len(fake.learned) == 0 {
		t.Fatal("nothing was learned")
	}

	before := len(fake.toldAccounts())
	_, err = c.Open(ctx(), id)
	must(t, err)
	if opens := len(fake.toldAccounts()) - before; opens != 1 {
		t.Errorf("opened %d times after a key was learned", opens)
	}
}

// Mail that teaches nothing leaves what was opened kept.
func TestMailTeachingNothingKeepsTheOpenedMessage(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "Plain", id: "p@example.org"}.bytes(), "INBOX")
	h.synced()
	arrived := h.rows(model.FolderInbox)[0].ID
	fake := newFake(t)
	ps := protections(fake)
	id := h.upsertInbox(h.inboxRow(9, "...", "t1", false))
	h.keepBody(ps, id, encryptedMime("..."))
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Protections = ps })
	_, err := c.Open(ctx(), id)
	must(t, err)

	must(t, h.syncerWith(ps).FetchBody(ctx(), arrived))

	before := len(fake.toldAccounts())
	_, err = c.Open(ctx(), id)
	must(t, err)
	if opens := len(fake.toldAccounts()) - before; opens != 0 {
		t.Errorf("opened %d times after mail that taught nothing", opens)
	}
}
