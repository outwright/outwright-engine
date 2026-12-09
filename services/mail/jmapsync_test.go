// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"encoding/base64"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// jmapMail is the mail harness's account as an account whose mail comes over JMAP, on a fake JMAP
// server that takes its password.
type jmapMail struct {
	*harness
	srv *jmapserver.Server
}

func newJMAPMail(t *testing.T, limits ...jmapserver.Limits) *jmapMail {
	t.Helper()
	return jmapMailOn(t, newHarness(t), limits...)
}

// jmapMailOn is newJMAPMail on the harness h.
func jmapMailOn(t *testing.T, h *harness, limits ...jmapserver.Limits) *jmapMail {
	t.Helper()
	srv := jmapserver.New(t)
	srv.AcceptPassword(imapserver.User, imapserver.Password)
	if len(limits) > 0 {
		srv.SetLimits(limits[0])
	}
	h.accounts.JMAPHost = func(model.Account) string { return srv.URL() }
	h.account.MailVia = model.MailViaJMAP
	must(t, h.store.SaveAccount(ctx(), h.account))
	return &jmapMail{harness: h, srv: srv}
}

// own is a JMAP syncer of the account outside a coordinator.
func (j *jmapMail) own() *JMAPSyncer {
	s := NewJMAPSyncer(Config{Account: j.account, Store: j.store, Accounts: j.accounts, Lock: j.lock,
		Now: func() time.Time { return fixedNow }, Journal: j.journal})
	j.t.Cleanup(s.Retire)
	return s
}

// synced is a syncer that has read the folders and synced the Inbox.
func (j *jmapMail) synced() *JMAPSyncer {
	j.t.Helper()
	s := j.own()
	must(j.t, s.SyncFolders(ctx()))
	must(j.t, s.SyncFolder(ctx(), j.folder(model.FolderInbox).ID))
	return s
}

// deliver files a message in the mailbox, received a day ago.
func (j *jmapMail) deliver(mailbox string, raw []byte) string {
	return j.srv.DeliverAt(mailbox, raw, daysAgo(1))
}

// other is a client of the fake as another of the owner's apps.
func (j *jmapMail) other() *jmap.Client {
	j.t.Helper()
	c, _, err := jmap.Open(ctx(), nil, j.srv.URL(), jmap.Auth{User: imapserver.User, Password: model.NewSecret(imapserver.Password)})
	must(j.t, err)
	return c
}

// email is the server's email of the id.
func (j *jmapMail) email(id string) (jmapserver.Email, bool) {
	for _, e := range j.srv.Emails() {
		if e.ID == id {
			return e, true
		}
	}
	return jmapserver.Email{}, false
}

// inMailbox is the server's emails in the mailbox named.
func (j *jmapMail) inMailbox(name string) []jmapserver.Email {
	box := j.srv.MailboxID(name)
	var out []jmapserver.Email
	for _, e := range j.srv.Emails() {
		if slices.Contains(e.MailboxIDs, box) {
			out = append(out, e)
		}
	}
	return out
}

// row is the folder's row of the subject.
func (j *jmapMail) row(kind model.FolderKind, subject string) model.MessageRow {
	j.t.Helper()
	for _, r := range j.rows(kind) {
		if r.Subject == subject {
			return r
		}
	}
	j.t.Fatalf("no %q in %s", subject, kind)
	return model.MessageRow{}
}

// count is how many of the requests are name.
func count(requests []string, name string) int {
	n := 0
	for _, r := range requests {
		if r == name {
			n++
		}
	}
	return n
}

// large is a message over textFirstOver: its text and HTML, and a file that makes it large; its
// type multipart/mixed, or signedOrEncrypted's when given.
func large(subject, text string, signedOrEncrypted string) []byte {
	file := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("synthetic data ", 12000)))
	var lines []string
	for len(file) > 76 {
		lines, file = append(lines, file[:76]), file[76:]
	}
	lines = append(lines, file)
	head := "From: Ann <ann@example.org>\r\nTo: jk@example.org\r\nSubject: " + subject +
		"\r\nDate: " + daysAgo(1).Format(time.RFC1123Z) + "\r\nMIME-Version: 1.0\r\n"
	switch signedOrEncrypted {
	case "signed":
		return []byte(head + "Content-Type: multipart/signed; protocol=\"application/pgp-signature\"; boundary=\"s\"\r\n\r\n" +
			"--s\r\nContent-Type: multipart/mixed; boundary=\"m\"\r\n\r\n--m\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" +
			text + "\r\n--m\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=\"a.bin\"\r\n" +
			"Content-Transfer-Encoding: base64\r\n\r\n" + strings.Join(lines, "\r\n") + "\r\n--m--\r\n" +
			"--s\r\nContent-Type: application/pgp-signature\r\n\r\n-----BEGIN PGP SIGNATURE-----\r\nAAAA\r\n-----END PGP SIGNATURE-----\r\n--s--\r\n")
	case "encrypted":
		return []byte(head + "Content-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=\"e\"\r\n\r\n" +
			"--e\r\nContent-Type: application/pgp-encrypted\r\n\r\nVersion: 1\r\n--e\r\nContent-Type: application/octet-stream\r\n\r\n" +
			"-----BEGIN PGP MESSAGE-----\r\n" + strings.Join(lines, "\r\n") + "\r\n-----END PGP MESSAGE-----\r\n--e--\r\n")
	}
	return []byte(head + "Content-Type: multipart/mixed; boundary=\"m\"\r\n\r\n--m\r\nContent-Type: multipart/alternative; boundary=\"a\"\r\n\r\n" +
		"--a\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + text + "\r\n--a\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>" +
		text + "</p>\r\n--a--\r\n--m\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=\"a.bin\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + strings.Join(lines, "\r\n") + "\r\n--m--\r\n")
}

// A folder synced once is brought in step after by Email/changes alone: nothing changed asks for
// nothing more, and new mail only for what is new.
func TestJMAPSyncByChanges(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	j.deliver("Inbox", msg{subject: "First"}.bytes())
	j.deliver("Inbox", msg{subject: "Second"}.bytes())
	s := j.synced()
	if got := sortedSubjects(j.rows(model.FolderInbox)); !slices.Equal(got, []string{"First", "Second"}) {
		t.Fatalf("inbox %v", got)
	}
	inbox := j.folder(model.FolderInbox).ID
	j.srv.ForgetRequests()
	must(t, s.SyncFolder(ctx(), inbox))
	if got := j.srv.Requests(); !slices.Equal(got, []string{"Email/changes"}) {
		t.Fatalf("a sync with nothing changed asked %v", got)
	}
	j.deliver("Inbox", msg{subject: "Third"}.bytes())
	j.srv.ForgetRequests()
	must(t, s.SyncFolder(ctx(), inbox))
	got := j.srv.Requests()
	if count(got, "Email/query") != 0 || count(got, "Email/changes") != 1 || count(got, "Email/get") == 0 {
		t.Fatalf("a sync with new mail asked %v", got)
	}
	if got := sortedSubjects(j.rows(model.FolderInbox)); !slices.Equal(got, []string{"First", "Second", "Third"}) {
		t.Fatalf("inbox %v", got)
	}
}

// A state the server can no longer tell changes from is answered by asking for the window again:
// what is held stays held (its body too), what changed is taken, what is new comes.
func TestJMAPRequeryOnCannotCalculate(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	kept := j.deliver("Inbox", msg{subject: "Kept"}.bytes())
	gone := j.deliver("Inbox", msg{subject: "Gone"}.bytes())
	s := j.synced()
	held := j.row(model.FolderInbox, "Kept")
	must(t, s.FetchBody(ctx(), held.ID))
	other := j.other()
	if _, err := other.SetEmails(ctx(), map[string]jmap.EmailUpdate{kept: {Keywords: map[string]bool{"$seen": true}}}, []string{gone}); err != nil {
		t.Fatal(err)
	}
	j.deliver("Inbox", msg{subject: "New"}.bytes())
	j.srv.ForgetStates()
	j.srv.ForgetRequests()
	must(t, s.SyncFolder(ctx(), j.folder(model.FolderInbox).ID))
	if count(j.srv.Requests(), "Email/query") != 1 {
		t.Fatalf("asked %v", j.srv.Requests())
	}
	if got := sortedSubjects(j.rows(model.FolderInbox)); !slices.Equal(got, []string{"Kept", "New"}) {
		t.Fatalf("inbox %v", got)
	}
	now := j.row(model.FolderInbox, "Kept")
	if now.ID != held.ID || !now.HasBody || !now.IsRead {
		t.Fatalf("the held row %+v (was %v)", now, held.ID)
	}
}

// Fetching ahead downloads each message's blob, side by side, never more at once than one less
// than the session's maxConcurrentRequests.
func TestJMAPAheadDownloadsBlobsWithinLimit(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t, jmapserver.Limits{MaxConcurrentRequests: 3})
	for _, subject := range []string{"A", "B", "C", "D", "E", "F", "G", "H"} {
		j.deliver("Inbox", msg{subject: subject}.bytes())
	}
	s := j.synced()
	var ids []model.MessageID
	for _, r := range j.rows(model.FolderInbox) {
		ids = append(ids, r.ID)
	}
	// Every download is held until two are on their way side by side; the most at once is counted
	// as they come.
	var mu sync.Mutex
	inFlight, peak := 0, 0
	sideBySide := newGate(t)
	j.accounts.ForgetJMAP(j.account.ID)
	j.accounts.JMAPHTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if !strings.Contains(r.URL.Path, "download") {
			return http.DefaultTransport.RoundTrip(r)
		}
		mu.Lock()
		inFlight++
		peak = max(peak, inFlight)
		mu.Unlock()
		defer func() {
			mu.Lock()
			inFlight--
			mu.Unlock()
		}()
		sideBySide.pass()
		return http.DefaultTransport.RoundTrip(r)
	})}
	waits := make(chan int, 1)
	s.aheadWaits = func(n int) {
		select {
		case waits <- n:
		default:
		}
	}
	j.srv.ForgetRequests()
	told := 0
	type fetched struct {
		n   int
		err error
	}
	done := make(chan fetched, 1)
	go func() {
		n, err := s.FetchAhead(ctx(), j.folder(model.FolderInbox).ID, ids, aheadAsk{Limit: 1 << 20,
			Each: func(model.MessageID, kept, error) bool { told++; return true }})
		done <- fetched{n, err}
	}()
	wait.Until(t, "two downloads side by side", func() bool { mu.Lock(); defer mu.Unlock(); return inFlight == 2 })
	// Fetching ahead waits for one of them before it starts a third: none more is under way.
	if got := wait.Recv(t, "fetching ahead to wait for a download", waits); got != 2 {
		t.Fatalf("%d downloads under way while it waits, want 2", got)
	}
	sideBySide.open()
	f := wait.Recv(t, "fetching ahead", done)
	n, err := f.n, f.err
	must(t, err)
	if n != 8 || told != 8 || count(j.srv.Requests(), "download") != 8 {
		t.Fatalf("kept %d, told %d, asked %v", n, told, j.srv.Requests())
	}
	mu.Lock()
	most := peak
	mu.Unlock()
	if most != 2 {
		t.Fatalf("peak %d in flight, want 2 (side by side, within the limit)", most)
	}
	for _, r := range j.rows(model.FolderInbox) {
		if !r.HasBody {
			t.Fatalf("%q has no body", r.Subject)
		}
	}
}

// An open of a large message shows its text from the parts' values first, with no download; its
// blob then replaces them.
func TestJMAPOpenTextFirst(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	j.deliver("Inbox", large("Report", "The quarter went well.", ""))
	s := j.synced()
	row := j.row(model.FolderInbox, "Report")
	if !textFirst(row) {
		t.Fatalf("the row is not opened text first: size %d", row.Size)
	}
	j.srv.ForgetRequests()
	shown, _, err := s.OpenText(ctx(), row.ID)
	must(t, err)
	if !shown || count(j.srv.Requests(), "download") != 0 {
		t.Fatalf("shown %v, asked %v", shown, j.srv.Requests())
	}
	parts, err := j.store.Parts(ctx(), row.ID)
	must(t, err)
	texts := textEntities(parts)
	if len(texts) == 0 || !strings.Contains(texts[0].TextBody+texts[0].HTMLBody, "The quarter went well.") {
		t.Fatalf("parts %d, texts %+v", len(parts), texts)
	}
	if _, err := s.takeWhole(ctx(), row.ID, RoleSync); err != nil {
		t.Fatal(err)
	}
	if parts, _ := j.store.Parts(ctx(), row.ID); len(parts) != 0 {
		t.Fatalf("the blob left %d parts", len(parts))
	}
	if now := j.row(model.FolderInbox, "Report"); !now.HasBody {
		t.Fatal("the whole body is not held")
	}
}

// A row held from before sizes were kept (size 0) is not taken for small: its open asks the Email's
// size with its text, and a large one is shown from its text, not downloaded whole.
func TestJMAPOpenTextFirstWithoutASize(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	j.deliver("Inbox", large("Report", "The quarter went well.", ""))
	s := j.synced()
	row := j.row(model.FolderInbox, "Report")
	j.forgetSize(row.ID)
	j.srv.ForgetRequests()
	shown, _, err := s.OpenText(ctx(), row.ID)
	must(t, err)
	if !shown || count(j.srv.Requests(), "download") != 0 {
		t.Fatalf("shown %v, asked %v", shown, j.srv.Requests())
	}
}

// A small message held without a size is still downloaded whole once its size is known.
func TestJMAPOpenSmallWithoutASizeTakesTheBlob(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	j.deliver("Inbox", msg{subject: "Short", id: "short@example.org"}.bytes())
	s := j.synced()
	row := j.row(model.FolderInbox, "Short")
	j.forgetSize(row.ID)
	shown, _, err := s.OpenText(ctx(), row.ID)
	must(t, err)
	if shown || !j.row(model.FolderInbox, "Short").HasBody {
		t.Fatalf("shown %v: the small message is not held whole", shown)
	}
}

// Signed and encrypted mail is never shown from body values: an open downloads its blob, and an
// encrypted one is not even asked for its values.
func TestJMAPProtectedGoesToBlob(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	j.deliver("Inbox", large("Signed", "Signed words.", "signed"))
	j.deliver("Inbox", large("Sealed", "", "encrypted"))
	s := j.synced()
	for _, subject := range []string{"Signed", "Sealed"} {
		row := j.row(model.FolderInbox, subject)
		j.srv.ForgetRequests()
		shown, k, err := s.OpenText(ctx(), row.ID)
		must(t, err)
		if shown || len(k.ids) == 0 || count(j.srv.Requests(), "download") != 1 {
			t.Fatalf("%s: shown %v, kept %v, asked %v", subject, shown, k.ids, j.srv.Requests())
		}
		if parts, _ := j.store.Parts(ctx(), row.ID); len(parts) != 0 {
			t.Fatalf("%s: %d parts held", subject, len(parts))
		}
		if subject == "Sealed" && count(j.srv.Requests(), "Email/get") != 0 {
			t.Fatalf("the encrypted message's values were asked for: %v", j.srv.Requests())
		}
	}
}

// A search on the server is one request, Email/query with Email/get of what it found by
// back-reference, across every mailbox searched; what it finds is brought in where it is.
func TestJMAPSearchOneRequest(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	j.deliver("Inbox", msg{subject: "Invoice March"}.bytes())
	j.deliver("Inbox", msg{subject: "Lunch"}.bytes())
	j.deliver("Archive", msg{subject: "Invoice February"}.bytes())
	j.deliver("Trash", msg{subject: "Invoice binned"}.bytes())
	s := j.own()
	must(t, s.SyncFolders(ctx()))
	j.srv.ForgetRequests()
	found, err := s.SearchServer(ctx(), ServerQuery{Subject: []string{"invoice"}}, 10)
	must(t, err)
	if got := j.srv.Requests(); !slices.Equal(got, []string{"Email/query", "Email/get"}) {
		t.Fatalf("asked %v", got)
	}
	if len(found) != 2 {
		t.Fatalf("found %d", len(found))
	}
	if got := subjects(j.rows(model.FolderInbox)); !slices.Equal(got, []string{"Invoice March"}) {
		t.Fatalf("inbox %v", got)
	}
	if got := subjects(j.rows(model.FolderArchive)); !slices.Equal(got, []string{"Invoice February"}) {
		t.Fatalf("archive %v", got)
	}
}

// Every kind of queued change reaches the server over JMAP: read, flagged, a report's keywords,
// moved, deleted (to Trash, then for good), a draft saved (once), a sent mail's copy filed in Sent
// (the draft gone), and folders made, renamed and deleted.
func TestJMAPQueueEveryKind(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	ids := map[string]string{}
	for _, subject := range []string{"Read me", "Flag me", "Junk me", "Move me", "Bin me"} {
		ids[subject] = j.deliver("Inbox", msg{subject: subject}.bytes())
	}
	c, _ := j.coordinator()
	must(t, c.AccountsChanged(ctx()))
	c.RefreshAll(ctx())
	s, ok := c.Syncer(j.account.ID)
	if !ok {
		t.Fatal("no syncer")
	}
	if _, isJMAP := s.(*JMAPSyncer); !isJMAP {
		t.Fatalf("the account's syncer is %T", s)
	}
	j.enqueue(model.SetRead(j.row(model.FolderInbox, "Read me").ID, true))
	j.enqueue(model.SetFlagged(j.row(model.FolderInbox, "Flag me").ID, true))
	j.enqueue(model.MoveReported(j.row(model.FolderInbox, "Junk me").ID, model.FolderJunk, model.ReportJunk))
	j.enqueue(model.MoveTo(j.row(model.FolderInbox, "Move me").ID, j.folder(model.FolderArchive).ID))
	j.enqueue(model.Delete(j.row(model.FolderInbox, "Bin me").ID))
	must(t, s.RunActions(ctx()))
	check := func(subject, mailbox, keyword string) {
		t.Helper()
		e, ok := j.email(ids[subject])
		if !ok || !slices.Equal(e.MailboxIDs, []string{j.srv.MailboxID(mailbox)}) || keyword != "" && !slices.Contains(e.Keywords, keyword) {
			t.Fatalf("%s on the server: %+v", subject, e)
		}
	}
	check("Read me", "Inbox", "$seen")
	check("Flag me", "Inbox", "$flagged")
	check("Junk me", "Junk", "$junk")
	check("Move me", "Archive", "")
	check("Bin me", "Trash", "")
	if len(j.pending()) != 0 {
		t.Fatalf("left queued %+v", j.pending())
	}

	// Deleted from Trash: for good.
	j.enqueue(model.Delete(j.row(model.FolderTrash, "Bin me").ID))
	must(t, s.RunActions(ctx()))
	if _, ok := j.email(ids["Bin me"]); ok {
		t.Fatal("the Email deleted from Trash is still there")
	}

	// A draft saved twice is one copy in Drafts; sent, its copy is in Sent and the draft gone.
	draft := j.localDraft(0, draftData(t, ""), "draft1@example.org")
	j.enqueue(model.SaveDraft(draft))
	must(t, s.RunActions(ctx()))
	j.enqueue(model.SaveDraft(draft))
	must(t, s.RunActions(ctx()))
	drafts := j.inMailbox("Drafts")
	if len(drafts) != 1 || !slices.Contains(drafts[0].Keywords, "$draft") {
		t.Fatalf("drafts on the server %+v", drafts)
	}
	j.enqueue(model.Send(draft))
	must(t, s.RunActions(ctx()))
	if len(j.smtp.Received()) != 1 {
		t.Fatalf("%d submitted", len(j.smtp.Received()))
	}
	sent := j.inMailbox("Sent")
	if len(sent) != 1 || !strings.Contains(string(sent[0].Raw), "draft1@example.org") || len(j.inMailbox("Drafts")) != 0 {
		t.Fatalf("sent %d, drafts %d", len(sent), len(j.inMailbox("Drafts")))
	}

	// Folders: made, renamed, deleted.
	made, err := c.CreateFolder(ctx(), j.account.ID, "Projects", nil)
	must(t, err)
	must(t, s.RunActions(ctx()))
	if j.srv.MailboxID("Projects") == "" {
		t.Fatalf("no Projects on the server: %+v", j.srv.Mailboxes())
	}
	if _, err := c.RenameFolder(ctx(), made.ID, "Plans"); err != nil {
		t.Fatal(err)
	}
	must(t, s.RunActions(ctx()))
	if j.srv.MailboxID("Plans") == "" || j.srv.MailboxID("Projects") != "" {
		t.Fatalf("after the rename: %+v", j.srv.Mailboxes())
	}
	must(t, c.DeleteFolder(ctx(), made.ID))
	must(t, s.RunActions(ctx()))
	if j.srv.MailboxID("Plans") != "" {
		t.Fatalf("after the delete: %+v", j.srv.Mailboxes())
	}
	if len(j.pending()) != 0 {
		t.Fatalf("left queued %+v", j.pending())
	}
}

// One Email in two mailboxes is a row in each folder, sharing its email_id: its body is downloaded
// once and held for both.
func TestJMAPOneEmailManyMailboxes(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	id := j.deliver("Inbox", msg{subject: "Both"}.bytes())
	other := j.other()
	if _, err := other.SetEmails(ctx(), map[string]jmap.EmailUpdate{id: {Mailboxes: map[string]bool{j.srv.MailboxID("Archive"): true}}}, nil); err != nil {
		t.Fatal(err)
	}
	s := j.synced()
	must(t, s.SyncFolder(ctx(), j.folder(model.FolderArchive).ID))
	in, archived := j.row(model.FolderInbox, "Both"), j.row(model.FolderArchive, "Both")
	twins, err := j.store.BodyTwins(ctx(), in.ID)
	must(t, err)
	if in.ID == archived.ID || !slices.Equal(twins, []model.MessageID{archived.ID}) {
		t.Fatalf("rows %v, %v; twins %v", in.ID, archived.ID, twins)
	}
	j.srv.ForgetRequests()
	must(t, s.FetchBody(ctx(), in.ID))
	if count(j.srv.Requests(), "download") != 1 || !j.row(model.FolderArchive, "Both").HasBody {
		t.Fatalf("asked %v; the archived copy has its body: %v", j.srv.Requests(), j.row(model.FolderArchive, "Both").HasBody)
	}
	// It leaves one mailbox: the other's row stays.
	if _, err := other.SetEmails(ctx(), map[string]jmap.EmailUpdate{id: {Mailboxes: map[string]bool{j.srv.MailboxID("Archive"): false}}}, nil); err != nil {
		t.Fatal(err)
	}
	must(t, s.SyncFolder(ctx(), j.folder(model.FolderArchive).ID))
	must(t, s.SyncFolder(ctx(), j.folder(model.FolderInbox).ID))
	if len(j.rows(model.FolderArchive)) != 0 || len(j.rows(model.FolderInbox)) != 1 {
		t.Fatalf("archive %d, inbox %d", len(j.rows(model.FolderArchive)), len(j.rows(model.FolderInbox)))
	}
}

// The coordinator watches a JMAP account on its event source: new mail is synced as soon as the
// server tells it, long before any poll or idle timeout.
func TestJMAPEventSourceTriggersSync(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	j.deliver("Inbox", msg{subject: "Before"}.bytes())
	c, _ := j.coordinator(func(cfg *CoordinatorConfig) { cfg.IdleTimeout = time.Hour })
	must(t, c.AccountsChanged(ctx()))
	j.start(c)
	inbox := func() int {
		f, ok, err := heldInbox(ctx(), j.store, j.account.ID)
		if err != nil || !ok {
			return 0
		}
		return len(j.rowsIn(f.ID))
	}
	wait.Until(t, "the Inbox was not synced", func() bool { return inbox() == 1 })
	wait.Until(t, "the event source was not opened", func() bool { return j.srv.OpenEventSources() == 1 })
	// The sync its opening asks for (the state may have moved while it was closed) is done first.
	wait.Until(t, "no sync after the event source opened", func() bool {
		r := j.srv.Requests()
		i := slices.Index(r, "eventsource")
		return i >= 0 && slices.Contains(r[i:], "Email/changes")
	})
	j.deliver("Inbox", msg{subject: "Pushed"}.bytes())
	wait.Until(t, "the new mail was not synced", func() bool { return inbox() == 2 })
}

// A send whose copy was filed in Sent but whose answer was lost files no second copy when it is
// tried again: the copy already there is found by its Message-ID.
func TestJMAPLostImportAnswerFilesOneSentCopy(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	c, _ := j.coordinator()
	must(t, c.AccountsChanged(ctx()))
	c.RefreshAll(ctx())
	s, _ := c.Syncer(j.account.ID)
	draft := j.localDraft(0, draftData(t, ""), "lost@example.org")
	j.enqueue(model.Send(draft))
	j.srv.LoseAnswer("Email/import")
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("a lost answer was taken as an answer")
	}
	_ = s.RunActions(ctx())
	if len(j.pending()) != 0 {
		t.Fatalf("left queued %+v", j.pending())
	}
	if n := len(j.smtp.Received()); n != 1 {
		t.Fatalf("%d submitted", n)
	}
	if sent := j.inMailbox("Sent"); len(sent) != 1 {
		t.Fatalf("%d copies in Sent", len(sent))
	}
}

// A server that answers a query with fewer ids than asked (its own limit, RFC 8620 §5.5) has its
// window asked for page by page: every message in it is held.
func TestJMAPWindowPagesPastTheServersLimit(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	j.srv.SetQueryLimit(3)
	for i := range 10 {
		j.deliver("Inbox", mail("letter "+strconv.Itoa(i)))
	}
	j.synced()
	if got := len(j.rows(model.FolderInbox)); got != 10 {
		t.Fatalf("%d of 10 held", got)
	}
}

// Older mail from a server whose limit is below what is asked comes in pages: older mail is said
// to be left while it is, and every message comes.
func TestJMAPOlderPastTheServersLimit(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	j.srv.SetQueryLimit(3)
	for i := range 7 {
		j.srv.DeliverAt("Inbox", mail("old "+strconv.Itoa(i)), fixedNow.AddDate(0, 0, -200-i))
	}
	s := j.synced()
	inbox := j.folder(model.FolderInbox).ID
	for range 10 {
		more, err := s.Older(ctx(), inbox, 5)
		must(t, err)
		if !more {
			break
		}
	}
	if got := len(j.rows(model.FolderInbox)); got != 7 {
		t.Fatalf("%d of 7 older held", got)
	}
}

// A window cut short of its start (more mail in it than a window holds) keeps where what is held
// reaches back to: Older brings in the rest of it.
func TestJMAPWindowCutIsFilledByOlder(t *testing.T) {
	was := maxJMAPWindow
	maxJMAPWindow = 3
	t.Cleanup(func() { maxJMAPWindow = was })
	j := newJMAPMail(t)
	for i := range 6 {
		j.srv.DeliverAt("Inbox", mail("recent "+strconv.Itoa(i)), fixedNow.Add(-time.Duration(i+1)*time.Hour))
	}
	s := j.synced()
	if got := len(j.rows(model.FolderInbox)); got != 3 {
		t.Fatalf("%d held of a window cut at 3", got)
	}
	for range 10 {
		more, err := s.Older(ctx(), j.folder(model.FolderInbox).ID, 2)
		must(t, err)
		if !more {
			break
		}
	}
	if got := len(j.rows(model.FolderInbox)); got != 6 {
		t.Fatalf("%d of 6 held after Older", got)
	}
}

// The event source is not read past a pause: once Disconnect (what a pause ends the run with) has
// returned, an Idle of the ended run opens nothing again. A refused sign-in stops the reader instead
// of asking again and again; a later Idle, once the account signs in, opens it again.
func TestEventSourceStopsOnPause(t *testing.T) {
	j := newJMAPMail(t)
	s := j.synced()
	waiting := wait.Context(t)
	first := make(chan struct{})
	go func() {
		_, _ = s.Idle(waiting, 0)
		close(first)
	}()
	wait.Until(t, "the event source was not opened", func() bool { return j.srv.OpenEventSources() == 1 })
	s.Disconnect()
	wait.Recv(t, "the Idle the pause ended", first)
	ended, stop := context.WithCancel(ctx())
	stop()
	_, _ = s.Idle(ended, 0)
	wait.Until(t, "the event source closed", func() bool { return j.srv.OpenEventSources() == 0 })
	if n := count(j.srv.Requests(), "eventsource"); n != 1 || j.srv.OpenEventSources() != 0 {
		t.Fatalf("opened %d times, %d open", n, j.srv.OpenEventSources())
	}

	// A retry would wait past the test's end: a reader that tries again is still watching.
	retry, retryMax := jmapWatchRetry, jmapWatchRetryMax
	jmapWatchRetry, jmapWatchRetryMax = time.Hour, time.Hour
	t.Cleanup(func() { jmapWatchRetry, jmapWatchRetryMax = retry, retryMax })
	j.srv.AcceptPassword(imapserver.User, "changed elsewhere")
	j.srv.ForgetRequests()
	// A refused sign-in ends the reader on its own: it is not tried again and again.
	idling, stopIdle := context.WithCancel(ctx())
	idled := make(chan struct{})
	go func() {
		_, _ = s.Idle(idling, 0)
		close(idled)
	}()
	wait.Until(t, "the reader to end on the refused sign-in", func() bool {
		asked := count(j.srv.Requests(), "eventsource") + count(j.srv.Requests(), "session")
		s.mu.Lock()
		defer s.mu.Unlock()
		return asked > 0 && !s.watching
	})
	stopIdle()
	wait.Recv(t, "the Idle to end", idled)
	if tries := count(j.srv.Requests(), "eventsource") + count(j.srv.Requests(), "session"); tries > 2 {
		t.Fatalf("asked %d times after a refused sign-in: %v", tries, j.srv.Requests())
	}
	j.srv.AcceptPassword(imapserver.User, imapserver.Password)
	again := wait.Context(t)
	go func() { _, _ = s.Idle(again, 0) }()
	wait.Until(t, "the event source was not opened after signing in again", func() bool { return j.srv.OpenEventSources() == 1 })
}

// A JMAP account's files, listed by the server's part ids, are numbered one way for mail.files
// and mail.attachment.
func TestJMAPFilesAndAttachmentNumberAlike(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	j.deliver("INBOX", large("Report", "The words.", "signed"))
	j.deliver("INBOX", []byte(strings.Join([]string{
		"From: bo@example.org", "To: jk@example.org", "Subject: Two files", "Date: " + daysAgo(1).Format(time.RFC1123Z),
		"MIME-Version: 1.0", `Content-Type: multipart/mixed; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "Both attached.",
		"--b1", `Content-Type: text/csv; name="a.csv"`, `Content-Disposition: attachment; filename="a.csv"`, "", "a,b",
		"--b1", "Content-Type: application/octet-stream", "Content-Disposition: attachment", "", "bytes",
		"--b1--", "",
	}, "\r\n")))
	j.synced()
	c, _ := j.coordinator()
	sameFiles(t, c, j.row(model.FolderInbox, "Two files").ID)
	// The server lists a signed message's signature, which reading the body does not show: it keeps
	// its index, so the file before it is the one listed.
	signed := j.row(model.FolderInbox, "Report")
	files, err := c.Files(ctx(), signed)
	must(t, err)
	part, _, err := c.Attachment(ctx(), signed.ID, 0)
	must(t, err)
	if len(files) == 0 || files[0].Name != "a.bin" || part.Name != "a.bin" {
		t.Errorf("listed %+v, fetched %+v", files, part)
	}
}

// Several held messages' keywords changed on the server at once all land at the next sync, each as
// the server has it, and one left alone stays as it was.
func TestJMAPStatesChangedTogetherAllLand(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	ids := map[string]string{}
	for _, subject := range []string{"Read", "Flagged", "Phishing", "Alone"} {
		ids[subject] = j.deliver("Inbox", msg{subject: subject}.bytes())
	}
	s := j.synced()
	if _, err := j.other().SetEmails(ctx(), map[string]jmap.EmailUpdate{
		ids["Read"]:     {Keywords: map[string]bool{"$seen": true}},
		ids["Flagged"]:  {Keywords: map[string]bool{"$flagged": true, "$seen": true}},
		ids["Phishing"]: {Keywords: map[string]bool{phishingKeyword: true}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	must(t, s.SyncFolder(ctx(), j.folder(model.FolderInbox).ID))
	want := map[string][3]bool{"Read": {true, false, false}, "Flagged": {true, true, false},
		"Phishing": {false, false, true}, "Alone": {false, false, false}}
	for subject, w := range want {
		r := j.row(model.FolderInbox, subject)
		if got := [3]bool{r.IsRead, r.IsFlagged, r.IsPhishing}; got != w {
			t.Errorf("%s: read, flagged, phishing %v, want %v", subject, got, w)
		}
	}
}
