// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// The IMAP extensions where the server offers them: NOTIFY watches the watch set in place of
// polling, COMPRESS=DEFLATE goes on every connection the broker opens, BINARY brings an open's
// text parts decoded.

// alertFolders adds Family and Work with alerts on, synced once as folders.
func alertFolders(h *harness) (family, work model.Folder) {
	h.t.Helper()
	h.imap.AddFolder("Family", "")
	h.imap.AddFolder("Work", "")
	must(h.t, h.syncer().SyncFolders(ctx()))
	family, work = h.folderAt("Family"), h.folderAt("Work")
	must(h.t, h.store.SetFolderAlerts(ctx(), family.ID, true))
	must(h.t, h.store.SetFolderAlerts(ctx(), work.ID, true))
	return family, work
}

func selectsOf(served []string, path string) int {
	return countServed(served, "SELECT "+strings.ToUpper(path)) + countServed(served, `SELECT "`+strings.ToUpper(path)+`"`)
}

// With NOTIFY, the watch set's folders are watched on the watching connection, not polled, and
// mail delivered to one of them is synced and told added.
func TestNotifyWatchesSet(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.OfferNotify()
	// A folder synced when opened, on screen: each pass of the watch polls it, after the watch
	// set's folders, so its SELECTs mark the passes.
	h.imap.AddFolder("Projects", "")
	family, work := alertFolders(h)
	c, r := h.coordinator(func(cfg *CoordinatorConfig) { cfg.WatchInterval = 50 * time.Millisecond })
	h.start(c)
	h.idling()
	wait.Until(t, "NOTIFY never set", func() bool { return h.imap.NotifyingSessions() > 0 })
	wait.Until(t, "NOTIFY to cover the watch set", func() bool {
		s, ok := c.Syncer(h.account.ID)
		if !ok {
			return false
		}
		covered := s.(*Syncer).Notifying()
		return covered[family.ID] && covered[work.ID]
	})
	// The show's own sync and the pass that was under way as the set was covered (passes run one
	// at a time, the set first) are both over once the folder on screen has been selected twice.
	h.imap.ForgetServedCommands()
	c.Show(ctx(), h.folderAt("Projects").ID)
	wait.Until(t, "the show's sync and the pass under way", func() bool { return selectsOf(h.imap.ServedCommands(), "Projects") >= 2 })
	h.imap.ForgetServedCommands()
	// Two passes begun since: each polls the folder on screen after the watch set, which it would
	// have polled first.
	wait.Until(t, "two passes of the watch", func() bool { return selectsOf(h.imap.ServedCommands(), "Projects") >= 2 })
	served := h.imap.ServedCommands()
	if n := selectsOf(served, "Family") + selectsOf(served, "Work"); n != 0 {
		t.Errorf("the watch set was polled %d times: %v", n, served)
	}
	h.imap.Deliver(mail("from the office"), "Work")
	wait.Until(t, "the delivery in the second folder never came", func() bool { return len(h.rowsIn(work.ID)) == 1 })
	wait.Until(t, "not told added", func() bool { return len(r.added(work.ID)) == 1 })
}

// Without NOTIFY, the watch set's folders are polled, and NOTIFY is never sent.
func TestPollingWhenNoNotify(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	_, work := alertFolders(h)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.WatchInterval = 50 * time.Millisecond })
	h.start(c)
	h.idling()
	h.imap.Deliver(mail("from the office"), "Work")
	wait.Until(t, "the folder with alerts was never polled", func() bool { return len(h.rowsIn(work.ID)) == 1 })
	if n := countServed(h.imap.ServedCommands(), "NOTIFY"); n != 0 {
		t.Errorf("NOTIFY sent %d times to a server without it", n)
	}
}

// A server that refuses NOTIFY SET leaves the watch set polled.
func TestPollingWhenNotifyRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.OfferNotify()
	h.imap.Refuse("NOTIFY", "", "NO [NOTIFICATIONOVERFLOW]", 0)
	_, work := alertFolders(h)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.WatchInterval = 50 * time.Millisecond })
	h.start(c)
	h.idling()
	h.imap.Deliver(mail("from the office"), "Work")
	wait.Until(t, "the folder with alerts was never polled", func() bool { return len(h.rowsIn(work.ID)) == 1 })
}

// Every connection the broker opens to a server offering COMPRESS=DEFLATE is compressed, and
// syncs as before.
func TestCompressNegotiated(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.OfferCompress()
	for i := range 3 {
		h.imap.Deliver(msg{subject: "compressed " + string(rune('a'+i)), body: strings.Repeat("Again and again. ", 400)}.bytes(), "INBOX")
	}
	h.synced()
	if n := len(h.rows(model.FolderInbox)); n != 3 {
		t.Fatalf("%d rows", n)
	}
	if n := countServed(h.imap.ServedCommands(), "COMPRESS DEFLATE"); n == 0 {
		t.Error("COMPRESS never sent")
	}
	if in, out := h.imap.CompressedBytes(); in == 0 || out == 0 {
		t.Errorf("compressed bytes: from the client %d, to it %d", in, out)
	}
}

// Without COMPRESS=DEFLATE offered, nothing asks for it.
func TestCompressNotAskedWhenNotOffered(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("plain"), "INBOX")
	h.synced()
	if n := countServed(h.imap.ServedCommands(), "COMPRESS"); n != 0 {
		t.Errorf("COMPRESS sent %d times", n)
	}
}

// With BINARY, an open's text part comes decoded, is held marked so, and reads as its text.
func TestBinaryPartMarkedDecodedWhenOpened(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.OfferBinary()
	text := "Die Protokolle sind angehängt."
	raw := withAttachment("Minutes", "TEXTPART", 5<<20, false)
	raw = []byte(strings.Replace(string(raw), "Content-Type: text/plain; charset=utf-8\r\n\r\nTEXTPART",
		"Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n"+
			base64.StdEncoding.EncodeToString([]byte(text)), 1))
	h.imap.Deliver(raw, "INBOX")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	id := h.rows(model.FolderInbox)[0].ID
	h.imap.HoldBodies()
	defer h.imap.ReleaseBodies()
	o := openedSoon(t, c, id)
	if strings.TrimSpace(o.Text) != text || !o.FromParts {
		t.Errorf("text %q, from parts %v", o.Text, o.FromParts)
	}
	parts, err := h.store.Parts(ctx(), id)
	must(t, err)
	decoded := false
	for _, p := range parts {
		if p.Section == "1" {
			decoded = p.Decoded && string(p.Data) == text
		}
		if p.Section == "1.MIME" && p.Decoded {
			t.Error("the MIME header marked decoded")
		}
	}
	if !decoded {
		t.Errorf("part 1 not held decoded: %+v", parts)
	}
}
