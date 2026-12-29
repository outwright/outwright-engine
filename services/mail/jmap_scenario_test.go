// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// TestAJMAPAccountsMail is an account whose mail is JMAP's: synced by changes, opened text first,
// searched on the server, one Email in many mailboxes, what changes elsewhere.
func TestAJMAPAccountsMail(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	inbox := func() model.FolderID { return j.folder(model.FolderInbox).ID }

	// 1. A folder synced once is brought in step after by Email/changes alone: nothing changed
	// asks for nothing more, and new mail only for what is new.
	kept := j.deliver("Inbox", msg{subject: "First"}.bytes())
	gone := j.deliver("Inbox", msg{subject: "Second"}.bytes())
	s := j.synced()
	if got := sortedSubjects(j.rows(model.FolderInbox)); !slices.Equal(got, []string{"First", "Second"}) {
		t.Fatalf("inbox %v", got)
	}
	j.srv.ForgetRequests()
	must(t, s.SyncFolder(ctx(), inbox()))
	if got := j.srv.Requests(); !slices.Equal(got, []string{"Email/changes"}) {
		t.Fatalf("a sync with nothing changed asked %v", got)
	}
	j.deliver("Inbox", msg{subject: "Third"}.bytes())
	j.srv.ForgetRequests()
	must(t, s.SyncFolder(ctx(), inbox()))
	if got := j.srv.Requests(); count(got, "Email/query") != 0 || count(got, "Email/changes") != 1 || count(got, "Email/get") == 0 {
		t.Fatalf("a sync with new mail asked %v", got)
	}

	// 2. A state the server can no longer tell changes from is answered by asking for the window
	// again: what is held stays held (its body too), what changed is taken, what is new comes.
	held := j.row(model.FolderInbox, "First")
	must(t, s.FetchBody(ctx(), held.ID))
	if _, err := j.other().SetEmails(ctx(), map[string]jmap.EmailUpdate{kept: {Keywords: map[string]bool{"$seen": true}}}, []string{gone}); err != nil {
		t.Fatal(err)
	}
	j.deliver("Inbox", msg{subject: "New"}.bytes())
	j.srv.ForgetStates()
	j.srv.ForgetRequests()
	must(t, s.SyncFolder(ctx(), inbox()))
	if count(j.srv.Requests(), "Email/query") != 1 {
		t.Fatalf("asked %v", j.srv.Requests())
	}
	if got := sortedSubjects(j.rows(model.FolderInbox)); !slices.Equal(got, []string{"First", "New", "Third"}) {
		t.Fatalf("inbox %v", got)
	}
	if now := j.row(model.FolderInbox, "First"); now.ID != held.ID || !now.HasBody || !now.IsRead {
		t.Fatalf("the held row %+v (was %v)", now, held.ID)
	}

	// 3. Several held messages' keywords changed elsewhere at once all land at the next sync, each
	// as the server has it, a change to an Email older than the window brings nothing in.
	ids := map[string]string{}
	for _, subject := range []string{"Read", "Flagged", "Phishing", "Alone"} {
		ids[subject] = j.deliver("Inbox", msg{subject: subject}.bytes())
	}
	old := j.srv.DeliverAt("Inbox", msg{subject: "long ago"}.bytes(), fixedNow.AddDate(-2, 0, 0))
	must(t, s.SyncFolder(ctx(), inbox()))
	if _, err := j.other().SetEmails(ctx(), map[string]jmap.EmailUpdate{
		ids["Read"]:     {Keywords: map[string]bool{"$seen": true}},
		ids["Flagged"]:  {Keywords: map[string]bool{"$flagged": true, "$seen": true}},
		ids["Phishing"]: {Keywords: map[string]bool{phishingKeyword: true}},
		old:             {Keywords: map[string]bool{"$flagged": true}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	must(t, s.SyncFolder(ctx(), inbox()))
	for subject, w := range map[string][3]bool{"Read": {true, false, false}, "Flagged": {true, true, false},
		"Phishing": {false, false, true}, "Alone": {false, false, false}} {
		r := j.row(model.FolderInbox, subject)
		if got := [3]bool{r.IsRead, r.IsFlagged, r.IsPhishing}; got != w {
			t.Errorf("%s: read, flagged, phishing %v, want %v", subject, got, w)
		}
	}
	if slices.Contains(subjects(j.rows(model.FolderInbox)), "long ago") {
		t.Errorf("a change to an older Email brought it in: %v", subjects(j.rows(model.FolderInbox)))
	}

	// 4. An open of a large message shows its text from the parts' values first, with no download,
	// and its blob then replaces them; a row held from before sizes were kept is not taken for
	// small; a small one is held whole; signed and encrypted mail goes to the blob, the encrypted
	// one not even asked for its values.
	j.deliver("Inbox", large("Report", "The quarter went well.", ""))
	j.deliver("Inbox", msg{subject: "Short", id: "short@example.org"}.bytes())
	j.deliver("Inbox", large("Signed", "Signed words.", "signed"))
	j.deliver("Inbox", large("Sealed", "", "encrypted"))
	must(t, s.SyncFolder(ctx(), inbox()))
	report := j.row(model.FolderInbox, "Report")
	if !textFirst(report) {
		t.Fatalf("the row is not opened text first: size %d", report.Size)
	}
	j.srv.ForgetRequests()
	shown, _, err := s.OpenText(ctx(), report.ID)
	must(t, err)
	if !shown || count(j.srv.Requests(), "download") != 0 {
		t.Fatalf("shown %v, asked %v", shown, j.srv.Requests())
	}
	parts, err := j.store.Parts(ctx(), report.ID)
	must(t, err)
	if texts := textEntities(parts); len(texts) == 0 || !strings.Contains(texts[0].TextBody+texts[0].HTMLBody, "The quarter went well.") {
		t.Fatalf("parts %d, texts %+v", len(parts), texts)
	}
	if _, err := s.takeWhole(ctx(), report.ID, RoleSync); err != nil {
		t.Fatal(err)
	}
	if parts, _ := j.store.Parts(ctx(), report.ID); len(parts) != 0 || !j.row(model.FolderInbox, "Report").HasBody {
		t.Fatalf("the blob left %d parts, the body held %v", len(parts), j.row(model.FolderInbox, "Report").HasBody)
	}
	j.forgetSize(report.ID)
	otherReport := j.deliver("Inbox", large("Report two", "More words.", ""))
	_ = otherReport
	must(t, s.SyncFolder(ctx(), inbox()))
	two := j.row(model.FolderInbox, "Report two")
	j.forgetSize(two.ID)
	j.srv.ForgetRequests()
	shown, _, err = s.OpenText(ctx(), two.ID)
	must(t, err)
	if !shown || count(j.srv.Requests(), "download") != 0 {
		t.Fatalf("without a size: shown %v, asked %v", shown, j.srv.Requests())
	}
	short := j.row(model.FolderInbox, "Short")
	j.forgetSize(short.ID)
	shown, _, err = s.OpenText(ctx(), short.ID)
	must(t, err)
	if shown || !j.row(model.FolderInbox, "Short").HasBody {
		t.Fatalf("shown %v: the small message is not held whole", shown)
	}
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
	// A message's text is shown from its values only when its whole structure was read and holds
	// no protected part.
	text := jmap.BodyPart{PartID: "1", Type: "text/plain"}
	e := jmap.Email{TextBody: []jmap.BodyPart{text}, BodyValues: map[string]jmap.BodyValue{"1": {Value: "Hello"}}}
	if valueParts(e) != nil {
		t.Error("an email of no structure read gave parts")
	}
	e.BodyStructure, e.Types = []jmap.BodyPart{text}, []string{"text/plain"}
	if valueParts(e) != nil {
		t.Error("an email whose structure was cut gave parts")
	}
	e.WholeStructure = true
	if len(valueParts(e)) == 0 {
		t.Error("an email of a whole plain structure gave no parts")
	}

	// 5. A search on the server is one request, Email/query with Email/get of what it found by
	// back-reference, across every mailbox searched; what it finds is brought in where it is.
	j.deliver("Inbox", msg{subject: "Invoice March"}.bytes())
	j.deliver("Archive", msg{subject: "Invoice February"}.bytes())
	j.deliver("Trash", msg{subject: "Invoice binned"}.bytes())
	must(t, s.SyncFolders(ctx()))
	j.srv.ForgetRequests()
	found, err := s.SearchServer(ctx(), ServerQuery{Subject: []string{"invoice"}}, 10)
	must(t, err)
	if got := j.srv.Requests(); !slices.Equal(got, []string{"Email/query", "Email/get"}) || len(found) != 2 {
		t.Fatalf("asked %v, found %d", got, len(found))
	}
	if got := subjects(j.rows(model.FolderArchive)); !slices.Equal(got, []string{"Invoice February"}) {
		t.Fatalf("archive %v", got)
	}

	// 6. One Email in two mailboxes is a row in each folder, sharing its email id: its body is
	// downloaded once and held for both; it leaves one mailbox and the other's row stays.
	both := j.deliver("Inbox", msg{subject: "Both"}.bytes())
	other := j.other()
	archiveBox := j.srv.MailboxID("Archive")
	if _, err := other.SetEmails(ctx(), map[string]jmap.EmailUpdate{both: {Mailboxes: map[string]bool{archiveBox: true}}}, nil); err != nil {
		t.Fatal(err)
	}
	must(t, s.SyncFolder(ctx(), inbox()))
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
	if _, err := other.SetEmails(ctx(), map[string]jmap.EmailUpdate{both: {Mailboxes: map[string]bool{archiveBox: false}}}, nil); err != nil {
		t.Fatal(err)
	}
	must(t, s.SyncFolder(ctx(), j.folder(model.FolderArchive).ID))
	must(t, s.SyncFolder(ctx(), inbox()))
	if slices.Contains(subjects(j.rows(model.FolderArchive)), "Both") || !slices.Contains(subjects(j.rows(model.FolderInbox)), "Both") {
		t.Fatalf("archive %v, inbox %v", subjects(j.rows(model.FolderArchive)), subjects(j.rows(model.FolderInbox)))
	}

	// 7. A JMAP account's files, listed by the server's part ids, are numbered one way for
	// mail.files and mail.attachment: a signed message's signature, which reading the body does not
	// show, keeps its index.
	j.deliver("INBOX", []byte(strings.Join([]string{
		"From: bo@example.org", "To: jk@example.org", "Subject: Two files", "Date: " + daysAgo(1).Format(time.RFC1123Z),
		"MIME-Version: 1.0", `Content-Type: multipart/mixed; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "Both attached.",
		"--b1", `Content-Type: text/csv; name="a.csv"`, `Content-Disposition: attachment; filename="a.csv"`, "", "a,b",
		"--b1", "Content-Type: application/octet-stream", "Content-Disposition: attachment", "", "bytes",
		"--b1--", "",
	}, "\r\n")))
	j.deliver("INBOX", large("Report three", "The words.", "signed"))
	must(t, s.SyncFolder(ctx(), inbox()))
	c, _ := j.coordinator()
	sameFiles(t, c, j.row(model.FolderInbox, "Two files").ID)
	signed := j.row(model.FolderInbox, "Report three")
	files, err := c.Files(ctx(), signed)
	must(t, err)
	part, _, err := c.Attachment(ctx(), signed.ID, 0)
	must(t, err)
	if len(files) == 0 || files[0].Name != "a.bin" || part.Name != "a.bin" {
		t.Errorf("listed %+v, fetched %+v", files, part)
	}
}

// TestJMAPFetchingAhead: fetching ahead downloads each message's blob side by side, never more at
// once than one less than the session allows, leaves the owner's open a request, and writes in
// groups.
func TestJMAPFetchingAhead(t *testing.T) {
	t.Parallel()

	// 1. Side by side, as many as the session allows but one: every download is held until four are
	// on their way, counted as they come.
	j := newJMAPMail(t, jmapserver.Limits{MaxConcurrentRequests: 5})
	for _, subject := range []string{"A", "B", "C", "D", "E", "F"} {
		j.deliver("Inbox", msg{subject: subject}.bytes())
	}
	s := j.synced()
	var ids []model.MessageID
	for _, r := range j.rows(model.FolderInbox) {
		ids = append(ids, r.ID)
	}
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
	wait.Until(t, "four downloads side by side", func() bool { mu.Lock(); defer mu.Unlock(); return inFlight == 4 })
	if got := wait.Recv(t, "fetching ahead to wait for a download", waits); got != 4 {
		t.Fatalf("%d downloads under way while it waits, want 4", got)
	}
	sideBySide.open()
	f := wait.Recv(t, "fetching ahead", done)
	must(t, f.err)
	mu.Lock()
	most := peak
	mu.Unlock()
	if f.n != 6 || told != 6 || count(j.srv.Requests(), "download") != 6 || most != 4 {
		t.Fatalf("kept %d, told %d, peak %d, asked %v", f.n, told, most, j.srv.Requests())
	}
	for _, r := range j.rows(model.FolderInbox) {
		if !r.HasBody {
			t.Fatalf("%q has no body", r.Subject)
		}
	}

	// 2. Fetching ahead leaves a request of the session's free: the owner's open of another
	// message is served at once, not after a download fetching ahead started first.
	o := newJMAPMail(t, jmapserver.Limits{MaxConcurrentRequests: 2})
	for _, subject := range []string{"A", "B", "C", "D", "E", "Mine"} {
		o.deliver("Inbox", msg{subject: subject}.bytes())
	}
	os := o.synced()
	var ahead []model.MessageID
	for _, r := range o.rows(model.FolderInbox) {
		if r.Subject != "Mine" {
			ahead = append(ahead, r.ID)
		}
	}
	var owner atomic.Bool
	downloads := newGate(t)
	o.accounts.ForgetJMAP(o.account.ID)
	o.accounts.JMAPHTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "download") && !owner.Load() {
			downloads.pass()
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	aheadDone := make(chan error, 1)
	go func() {
		_, err := os.FetchAhead(ctx(), o.folder(model.FolderInbox).ID, ahead, aheadAsk{Limit: 1 << 20})
		aheadDone <- err
	}()
	downloads.whenReached(t, "fetching ahead's download")
	owner.Store(true)
	var err error
	wait.Returns(t, "the owner's open, which waited behind fetching ahead's downloads", func() {
		_, err = os.TakeBody(ctx(), o.row(model.FolderInbox, "Mine").ID)
	})
	must(t, err)
	downloads.open()
	must(t, wait.Recv(t, "fetching ahead", aheadDone))

	// 3. The bodies that came are written in groups: the writes do not grow with the messages.
	commitsFor := func(n int) int64 {
		w := jmapMailOn(t, newHarness(t, harnessOptions{store: stillClock}), jmapserver.Limits{MaxConcurrentRequests: 4})
		for i := range n {
			w.deliver("Inbox", msg{subject: fmt.Sprintf("Minutes %d", i)}.bytes())
		}
		ws := w.synced()
		var all []model.MessageID
		for _, r := range w.rows(model.FolderInbox) {
			all = append(all, r.ID)
		}
		before := w.store.Commits()
		kept, err := ws.FetchAhead(ctx(), w.folder(model.FolderInbox).ID, all, aheadAsk{Limit: 1 << 20})
		must(t, err)
		if kept != n {
			t.Fatalf("kept %d of %d", kept, n)
		}
		return w.store.Commits() - before
	}
	if few, many := commitsFor(2), commitsFor(8); many != few {
		t.Errorf("fetching 2 ahead took %d writes, 8 %d: the writes grow with the messages", few, many)
	}

	// 4. A proxy that limits requests (429), with a Retry-After and without one: the wait is what
	// it asks, else the backoff, every body still comes, and from then on the downloads are spaced
	// rather than fired as fast as they are answered. The owner's open is not spaced.
	for _, asked := range []struct {
		retryAfter string
		pause      time.Duration
	}{{"2", 2 * time.Second}, {"", time.Second}} {
		// Two requests at once leave fetching ahead one: the downloads go one after another, so
		// every one after the 429 comes after the wait (side by side, the others could all be done
		// before the 429 is answered).
		p := newJMAPMail(t, jmapserver.Limits{MaxConcurrentRequests: 2})
		for _, subject := range []string{"A", "B", "C", "D", "E", "F", "Mine"} {
			p.deliver("Inbox", msg{subject: subject}.bytes())
		}
		ps := p.synced()
		var rest []model.MessageID
		for _, r := range p.rows(model.FolderInbox) {
			if r.Subject != "Mine" {
				rest = append(rest, r.ID)
			}
		}
		clock := &handClock{now: fixedNow}
		p.accounts.ForgetJMAP(p.account.ID)
		p.accounts.JMAPHTTP = httpx.New(httpx.Config{Protocol: "jmap",
			Waits: &retry.Waits{Now: clock.read, After: clock.after, Jitter: func(n int64) int64 { return n - 1 }}})
		p.srv.LimitDownloads(1, asked.retryAfter)
		kept, err := ps.FetchAhead(ctx(), p.folder(model.FolderInbox).ID, rest, aheadAsk{Limit: 1 << 20})
		must(t, err)
		waited := clock.taken()
		spaced := 0
		for _, d := range waited {
			if d > 0 && d < time.Second {
				spaced++
			}
		}
		if kept != 6 || !slices.Contains(waited, asked.pause) || spaced < len(rest)-1 {
			t.Fatalf("Retry-After %q: kept %d of 6, waited %v, want %v once and the downloads after it spaced",
				asked.retryAfter, kept, waited, asked.pause)
		}
		_, err = ps.TakeBody(ctx(), p.row(model.FolderInbox, "Mine").ID)
		must(t, err)
		if waited := clock.taken(); len(waited) != 0 {
			t.Fatalf("the owner's open waited %v", waited)
		}
		// Nor is the owner's change, sent by a sync nobody waits for.
		p.enqueue(model.SetFlagged(p.row(model.FolderInbox, "Mine").ID, true))
		must(t, ps.RunActions(retry.Paced(ctx())))
		if waited := clock.taken(); len(waited) != 0 || len(p.pending()) != 0 {
			t.Fatalf("the owner's change waited %v, %d queued", waited, len(p.pending()))
		}
	}
}

// handClock is a clock only its waits move: each is over at once, and kept.
type handClock struct {
	mu    sync.Mutex
	now   time.Time
	waits []time.Duration
}

func (c *handClock) read() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *handClock) after(d time.Duration, f func()) (stop func() bool) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.waits = append(c.waits, d)
	c.mu.Unlock()
	f()
	return func() bool { return false }
}

// taken is the waits since it was last asked.
func (c *handClock) taken() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.waits
	c.waits = nil
	return w
}

// jmapFaults is a JMAP session's transport the test sets faults on: a destroy that fails once, a
// search held until released.
type jmapFaults struct {
	failDestroy atomic.Bool
	searchWord  atomic.Value
	asked       chan struct{}
	release     chan struct{}
	once        sync.Once
}

func newJMAPFaults() *jmapFaults {
	return &jmapFaults{asked: make(chan struct{}, 1), release: make(chan struct{})}
}

func (f *jmapFaults) letGo() { f.once.Do(func() { close(f.release) }) }

func (f *jmapFaults) client() *http.Client {
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Body == nil {
			return http.DefaultTransport.RoundTrip(r)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if f.failDestroy.Load() && bytes.Contains(body, []byte(`"destroy"`)) && f.failDestroy.CompareAndSwap(true, false) {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody, Request: r}, nil
		}
		if word, _ := f.searchWord.Load().(string); word != "" && bytes.Contains(body, []byte(word)) {
			select {
			case f.asked <- struct{}{}:
			default:
			}
			<-f.release
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
}

// TestChangesReachJMAP: every kind of the owner's queued changes reaches the server over JMAP.
func TestChangesReachJMAP(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	faults := newJMAPFaults()
	t.Cleanup(faults.letGo)
	j.accounts.JMAPHTTP = faults.client()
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

	// 1. Read, flagged, a report's keywords, moved and deleted reach the server, each Email in the
	// mailbox it belongs.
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

	// 2. Deleted from Trash: for good, but only while Trash is the Email's one mailbox: one restored
	// meanwhile by another app is left where it went, one in Trash and elsewhere only leaves Trash.
	j.enqueue(model.Delete(j.row(model.FolderTrash, "Bin me").ID))
	must(t, s.RunActions(ctx()))
	if _, ok := j.email(ids["Bin me"]); ok {
		t.Fatal("the Email deleted from Trash is still there")
	}
	restored := j.deliver("Trash", msg{subject: "restored"}.bytes())
	both := j.deliver("Trash", msg{subject: "both"}.bytes())
	must(t, s.SyncFolder(ctx(), j.folder(model.FolderTrash).ID))
	j.enqueue(model.Delete(j.row(model.FolderTrash, "restored").ID))
	j.enqueue(model.Delete(j.row(model.FolderTrash, "both").ID))
	trash, inbox, archive := j.srv.MailboxID("Trash"), j.srv.MailboxID("Inbox"), j.srv.MailboxID("Archive")
	_, err := j.other().SetEmails(ctx(), map[string]jmap.EmailUpdate{
		restored: {Mailboxes: map[string]bool{trash: false, inbox: true}},
		both:     {Mailboxes: map[string]bool{archive: true}},
	}, nil)
	must(t, err)
	must(t, s.RunActions(ctx()))
	if e, ok := j.email(restored); !ok || !slices.Equal(e.MailboxIDs, []string{inbox}) {
		t.Fatalf("the Email restored to the Inbox: %+v (kept %v)", e, ok)
	}
	if e, ok := j.email(both); !ok || !slices.Equal(e.MailboxIDs, []string{archive}) {
		t.Fatalf("the Email in Trash and Archive: %+v (kept %v)", e, ok)
	}

	// 3. A draft saved twice is one copy in Drafts; sent, its copy is in Sent and the draft gone.
	draft := j.localDraft(0, draftData(t, ""), "draft1@example.org")
	j.enqueue(model.SaveDraft(draft))
	must(t, s.RunActions(ctx()))
	j.enqueue(model.SaveDraft(draft))
	must(t, s.RunActions(ctx()))
	if drafts := j.inMailbox("Drafts"); len(drafts) != 1 || !slices.Contains(drafts[0].Keywords, "$draft") {
		t.Fatalf("drafts on the server %+v", drafts)
	}
	j.enqueue(model.Send(draft))
	must(t, s.RunActions(ctx()))
	sent := j.inMailbox("Sent")
	if len(j.smtp.Received()) != 1 || len(sent) != 1 || !strings.Contains(string(sent[0].Raw), "draft1@example.org") || len(j.inMailbox("Drafts")) != 0 {
		t.Fatalf("%d submitted, sent %d, drafts %d", len(j.smtp.Received()), len(sent), len(j.inMailbox("Drafts")))
	}

	// 4. A draft saved again is one Email in Drafts whatever a try met: an import whose answer was
	// lost is the copy kept (found by its Message-ID), and a destroy of the copy saved before that
	// failed is made by the next try; a send whose copy's answer was lost files no second copy.
	for _, fault := range []string{"lost import answer", "failed destroy"} {
		id := "again-" + strings.ReplaceAll(fault, " ", "-") + "@example.org"
		d := j.localDraft(0, draftData(t, id), id)
		j.enqueue(model.SaveDraft(d))
		must(t, s.RunActions(ctx()))
		j.enqueue(model.SaveDraft(d))
		if fault == "lost import answer" {
			j.srv.LoseAnswer("Email/import")
		} else {
			faults.failDestroy.Store(true)
		}
		if err := s.RunActions(ctx()); err == nil {
			t.Fatalf("%s: the try that met the fault succeeded", fault)
		}
		must(t, s.RunActions(ctx()))
		same := 0
		for _, e := range j.inMailbox("Drafts") {
			if strings.Contains(string(e.Raw), id) {
				same++
			}
		}
		if same != 1 || len(j.pending()) != 0 {
			t.Fatalf("%s: %d copies on the server, %d queued", fault, same, len(j.pending()))
		}
	}
	lost := j.localDraft(0, draftData(t, "lost@example.org"), "lost@example.org")
	j.enqueue(model.Send(lost))
	j.srv.LoseAnswer("Email/import")
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("a lost answer was taken as an answer")
	}
	_ = s.RunActions(ctx())
	copies := 0
	for _, e := range j.inMailbox("Sent") {
		if strings.Contains(string(e.Raw), "lost@example.org") {
			copies++
		}
	}
	if len(j.pending()) != 0 || len(j.smtp.Received()) != 2 || copies != 1 {
		t.Fatalf("%d queued, %d submitted, %d copies in Sent", len(j.pending()), len(j.smtp.Received()), copies)
	}

	// 5. Folders made, renamed and deleted.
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

	// 6. A server search over JMAP is asked outside the account's turn: a change queued meanwhile
	// reaches the server without waiting for a slow search's answer.
	read := j.deliver("Inbox", msg{subject: "read me"}.bytes())
	must(t, s.SyncFolder(ctx(), j.folder(model.FolderInbox).ID))
	j.accounts.ForgetJMAP(j.account.ID)
	faults.searchWord.Store("quarterly")
	searched := make(chan error, 1)
	go func() {
		_, err := s.SearchServer(ctx(), ServerQuery{Subject: []string{"quarterly"}}, 10)
		searched <- err
	}()
	wait.Recv(t, "the search to ask the server", faults.asked)
	j.enqueue(model.SetRead(j.row(model.FolderInbox, "read me").ID, true))
	ran := make(chan error, 1)
	go func() { ran <- s.RunActions(ctx()) }()
	// The search's answer is held: a change that waited behind it would never run.
	must(t, wait.Recv(t, "the queued change, which waited behind the search", ran))
	faults.letGo()
	must(t, <-searched)
	if e, ok := j.email(read); !ok || !slices.Contains(e.Keywords, "$seen") {
		t.Fatalf("the read mark did not reach the server: %+v", e)
	}
}

// TestJMAPWatch: a JMAP account is watched on its server's event source: new mail is synced as
// soon as the server tells, the reader ends with a pause or a refused sign-in, and a source that
// closes at once or keeps failing is opened less and less often and noted once.
func TestJMAPWatch(t *testing.T) {
	t.Parallel()

	// 1. The coordinator syncs new mail as soon as the server tells it, long before any poll.
	j := newJMAPMail(t)
	j.deliver("Inbox", msg{subject: "Before"}.bytes())
	c, _ := j.coordinator(func(cfg *CoordinatorConfig) { cfg.IdleTimeout = time.Hour })
	must(t, c.AccountsChanged(ctx()))
	j.start(c)
	held := func() int {
		f, ok, err := heldInbox(ctx(), j.store, j.account.ID)
		if err != nil || !ok {
			return 0
		}
		return len(j.rowsIn(f.ID))
	}
	wait.Until(t, "the Inbox was not synced", func() bool { return held() == 1 })
	wait.Until(t, "the event source was not opened", func() bool { return j.srv.OpenEventSources() == 1 })
	wait.Until(t, "no sync after the event source opened", func() bool {
		r := j.srv.Requests()
		i := slices.Index(r, "eventsource")
		return i >= 0 && slices.Contains(r[i:], "Email/changes")
	})
	j.deliver("Inbox", msg{subject: "Pushed"}.bytes())
	wait.Until(t, "the new mail was not synced", func() bool { return held() == 2 })

	// 2. The event source is not read past a pause: once Disconnect has returned, an Idle of the
	// ended run opens nothing again. A refused sign-in stops the reader instead of asking again and
	// again; a later Idle, once the account signs in, opens it again.
	p := newJMAPMail(t)
	s := p.syncedWith(func(c *Config) { c.jmapWatchRetry, c.jmapWatchRetryMax = time.Hour, time.Hour })
	waiting := wait.Context(t)
	first := make(chan struct{})
	go func() {
		_, _ = s.Idle(waiting, 0)
		close(first)
	}()
	wait.Until(t, "the event source was not opened", func() bool { return p.srv.OpenEventSources() == 1 })
	s.Disconnect()
	wait.Recv(t, "the Idle the pause ended", first)
	ended, stop := context.WithCancel(ctx())
	stop()
	_, _ = s.Idle(ended, 0)
	wait.Until(t, "the event source closed", func() bool { return p.srv.OpenEventSources() == 0 })
	if n := count(p.srv.Requests(), "eventsource"); n != 1 {
		t.Fatalf("opened %d times", n)
	}
	p.srv.AcceptPassword(imapserver.User, "changed elsewhere")
	p.srv.ForgetRequests()
	idling, stopIdle := context.WithCancel(ctx())
	idled := make(chan struct{})
	go func() {
		_, _ = s.Idle(idling, 0)
		close(idled)
	}()
	wait.Until(t, "the reader to end on the refused sign-in", func() bool {
		asked := count(p.srv.Requests(), "eventsource") + count(p.srv.Requests(), "session")
		s.mu.Lock()
		defer s.mu.Unlock()
		return asked > 0 && !s.watching
	})
	stopIdle()
	wait.Recv(t, "the Idle to end", idled)
	if tries := count(p.srv.Requests(), "eventsource") + count(p.srv.Requests(), "session"); tries > 2 {
		t.Fatalf("asked %d times after a refused sign-in: %v", tries, p.srv.Requests())
	}
	p.srv.AcceptPassword(imapserver.User, imapserver.Password)
	again := wait.Context(t)
	go func() { _, _ = s.Idle(again, 0) }()
	wait.Until(t, "the event source was not opened after signing in again", func() bool { return p.srv.OpenEventSources() == 1 })

	// 3. An event source the server answers and closes at once is not opened again every second:
	// the waits between the openings grow. A stream that stayed up most of a minute before it was
	// cut is opened again at once, each time. Nothing is noted for either.
	w := newJMAPMail(t)
	w.srv.CloseEventSourcesAtOnce(true)
	const retryFirst, retryLongest = 4 * time.Second, 64 * time.Second
	ws := w.syncedWith(func(c *Config) { c.jmapWatchRetry, c.jmapWatchRetryMax = retryFirst, retryLongest })
	var step, ticks atomic.Int64
	base := time.Now()
	ws.now = func() time.Time { return base.Add(time.Duration(ticks.Add(step.Load()))) }
	asked, enough := make(chan time.Duration), make(chan struct{})
	count := 0
	ws.watchWait = func(d time.Duration) <-chan time.Time {
		if count++; count == 5 {
			w.srv.CloseEventSourcesAtOnce(false)
			w.srv.CutEventSources(true)
			step.Store(int64(59 * time.Second))
		}
		fired := make(chan time.Time, 1)
		select {
		case asked <- d:
			fired <- time.Time{}
		case <-enough:
		}
		return fired
	}
	go func() { _, _ = ws.Idle(wait.Context(t), 0) }()
	var waits, afterCuts []time.Duration
	for range 5 {
		waits = append(waits, wait.Recv(t, "the wait before the event source is opened again", asked))
	}
	// The account's turn is held while the streams are cut, so the lowered ping waits in line to be
	// kept and the watch is stopped meanwhile: it is kept all the same.
	must(t, ws.lock.Acquire(ctx()))
	for range 4 {
		afterCuts = append(afterCuts, wait.Recv(t, "the wait after a stream was cut", asked))
	}
	wait.Until(t, "the lowered ping to wait for the account's turn", func() bool { return ws.lock.Waiting() > 0 })
	close(enough)
	ws.Disconnect()
	ws.lock.Release()
	for i := 1; i < len(waits); i++ {
		if waits[i] <= waits[i-1] {
			t.Fatalf("waits %v do not grow", waits)
		}
	}
	if waits[0] < retryFirst || waits[0] > retryFirst+retryFirst/2 {
		t.Fatalf("the first wait %v is not the retry set, %v", waits[0], retryFirst)
	}
	for _, d := range afterCuts {
		if d >= 2*retryFirst {
			t.Fatalf("waits after streams that stayed up %v", afterCuts)
		}
	}
	if got := w.journal.givenUp(); len(got) != 0 {
		t.Errorf("journal %v", got)
	}
	// Cut twice at the same quiet since its last line, it was cut for being quiet: it asks for a
	// ping of half that from then on, kept for the account, and a syncer made anew asks for it at once.
	pings := w.srv.EventSourcePings()
	if len(pings) < 9 || slices.ContainsFunc(pings[:7], func(p int) bool { return p != 300 }) ||
		slices.ContainsFunc(pings[7:], func(p int) bool { return p != 30 }) {
		t.Fatalf("pings asked %v", pings)
	}
	wait.Until(t, "the ping kept for the account", func() bool {
		v, ok, err := w.store.AccountSetting(ctx(), w.account.ID, store.SettingEventSourcePing)
		return err == nil && ok && v == "30"
	})
	anew := w.own()
	streamed := make(chan struct{}, 1)
	anew.watchWait = func(time.Duration) <-chan time.Time {
		select {
		case streamed <- struct{}{}:
		default:
		}
		return make(chan time.Time)
	}
	go func() { _, _ = anew.Idle(wait.Context(t), 0) }()
	wait.Recv(t, "the new syncer's stream", streamed)
	anew.Disconnect()
	if after := w.srv.EventSourcePings()[len(pings):]; len(after) == 0 || after[0] != 30 {
		t.Errorf("pings asked after a restart %v", after)
	}

	// 4. An event source that keeps failing is noted once while it fails the same, however often it
	// is opened again; once a stream opened, the next failure is noted anew.
	f := newJMAPMail(t)
	fs := f.synced()
	f.srv.Refuse(500)
	failed, done := make(chan time.Duration), make(chan struct{})
	opened := 0
	fs.watchWait = func(d time.Duration) <-chan time.Time {
		switch opened++; opened {
		case 3:
			f.srv.Refuse(0)
			f.srv.CloseEventSourcesAtOnce(true)
		case 4:
			f.srv.Refuse(500)
		}
		fired := make(chan time.Time, 1)
		select {
		case failed <- d:
			fired <- time.Time{}
		case <-done:
		}
		return fired
	}
	go func() { _, _ = fs.Idle(wait.Context(t), 0) }()
	for range 5 {
		wait.Recv(t, "the wait after the event source failed", failed)
	}
	close(done)
	fs.Disconnect()
	if got := f.journal.givenUp(); !slices.Equal(got, []string{"mail:jmap.status.500", "mail:jmap.status.500"}) {
		t.Errorf("journal %v", got)
	}
}

// TestJMAPWindowsAndPages: a server that answers a query with fewer ids than asked (its own limit,
// RFC 8620 5.5) has its window asked for page by page, a window cut short of its start is filled by
// older mail, mail in the second a cut ends in is still brought in, and a folder asked for again in
// full is compared a page of held Emails at a time.
func TestJMAPWindowsAndPages(t *testing.T) {
	t.Parallel()

	// 1. The server's limit is below what is asked: the window comes in pages and so does older mail.
	j := newJMAPMail(t)
	j.srv.SetQueryLimit(3)
	for i := range 7 {
		j.deliver("Inbox", mail(fmt.Sprintf("letter %d", i)))
	}
	for i := range 5 {
		j.srv.DeliverAt("Archive", mail(fmt.Sprintf("old %d", i)), fixedNow.AddDate(0, 0, -200-i))
	}
	s := j.synced()
	if got := len(j.rows(model.FolderInbox)); got != 7 {
		t.Fatalf("%d of 7 held", got)
	}
	must(t, s.SyncFolder(ctx(), j.folder(model.FolderArchive).ID))
	for range 10 {
		more, err := s.Older(ctx(), j.folder(model.FolderArchive).ID, 4)
		must(t, err)
		if !more {
			break
		}
	}
	if got := len(j.rows(model.FolderArchive)); got != 5 {
		t.Fatalf("%d of 5 older held", got)
	}

	// 2. A window cut short of its start keeps where what is held reaches back to: Older brings in
	// the rest, mail received in the same second as the cut's end too (the bound is inclusive and
	// what is held is not taken twice).
	c := newJMAPMail(t)
	for i := range 4 {
		c.srv.DeliverAt("Inbox", mail(fmt.Sprintf("recent %d", i)), fixedNow.Add(-time.Duration(i+1)*time.Hour))
	}
	at := fixedNow.Add(-10 * time.Hour)
	for i := range 4 {
		c.srv.DeliverAt("Inbox", mail(fmt.Sprintf("same %d", i)), at)
	}
	cs := c.syncedWith(func(c *Config) { c.jmapWindow = 3 })
	if got := len(c.rows(model.FolderInbox)); got != 3 {
		t.Fatalf("%d held of a window cut at 3", got)
	}
	for range 20 {
		more, err := cs.Older(ctx(), c.folder(model.FolderInbox).ID, 2)
		must(t, err)
		if !more {
			break
		}
	}
	if got := len(c.rows(model.FolderInbox)); got != 8 {
		t.Fatalf("%d of 8 held after Older: %v", got, subjects(c.rows(model.FolderInbox)))
	}

	// 3. A folder asked for again in full (the server could not tell what changed) is compared a
	// page of held Emails at a time, the changes in several pages all land; a round of changes looks
	// up only the Emails it names.
	const page = 2
	p := newJMAPMail(t)
	var emails, left []string
	for i := range 7 {
		subject := fmt.Sprintf("m%d", i)
		emails = append(emails, p.deliver("Inbox", msg{subject: subject}.bytes()))
		if i != 0 && i != 3 && i != 6 {
			left = append(left, subject)
		}
	}
	ps := p.syncedWith(func(c *Config) { c.indexPage = page })
	var pages []int
	ps.heldRead = func(n int) { pages = append(pages, n) }
	landed := func() {
		t.Helper()
		if got := sortedSubjects(p.rows(model.FolderInbox)); !slices.Equal(got, left) {
			t.Errorf("held %v, want %v", got, left)
		}
		if !p.row(model.FolderInbox, "m4").IsRead {
			t.Error("m4 not read")
		}
	}
	if _, err := p.other().SetEmails(ctx(), map[string]jmap.EmailUpdate{emails[4]: {Keywords: map[string]bool{"$seen": true}}},
		[]string{emails[0], emails[3], emails[6]}); err != nil {
		t.Fatal(err)
	}
	must(t, ps.SyncFolder(ctx(), p.folder(model.FolderInbox).ID))
	landed()
	if read := slices.Max(append(pages, 0)); len(pages) != 0 {
		t.Errorf("read %d held (pages %v) for a round of changes", read, pages)
	}
	pages = nil
	more := p.deliver("Inbox", msg{subject: "m7"}.bytes())
	_ = more
	left = append(left, "m7")
	p.srv.ForgetStates()
	must(t, ps.SyncFolder(ctx(), p.folder(model.FolderInbox).ID))
	landed()
	if len(pages) < 3 || slices.Max(pages) > page {
		t.Errorf("held read in pages of %v", pages)
	}
}

// TestAJMAPAccountPointedAtAnotherMailbox: an account over JMAP pointed at another mailbox (another
// user name here) has the new server asked whether it offers JMAP, as an account added has, and its
// mail comes in from the new server's window: nothing of the old server's numbering is carried over.
//
// A pass over the accounts that read them before the change, and ends after it was told, never
// puts the old mailbox back.
//
// A refresh of the old mailbox still under way when the account is pointed at another, its mail
// fetched and not yet written, writes nothing into the folders the account keeps.
func TestAJMAPAccountPointedAtAnotherMailbox(t *testing.T) {
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "old", id: "o@example.org"}.bytes(), daysAgo(1), "")
	other := jmapserver.New(t)
	const user = "other@example.org"
	other.AcceptPassword(user, imapserver.Password)
	other.DeliverAt("Inbox", msg{subject: "new", id: "n@example.org"}.bytes(), daysAgo(1))
	old := m.srv
	m.accounts.JMAPHost = func(a model.Account) string {
		if a.User == user {
			return other.URL()
		}
		return old.URL()
	}
	// A refresh of the old mailbox is held once its mail is numbered, before it is written.
	numbered, written := make(chan struct{}), make(chan struct{})
	var numberedOnce sync.Once
	c, _ := m.coordinator(func(cfg *CoordinatorConfig) {
		cfg.shape = func(sc *Config) {
			sc.beforeRows = func(a model.Account) {
				if a.User == imapserver.User {
					numberedOnce.Do(func() {
						close(numbered)
						<-written
					})
				}
			}
		}
	})
	// A pass that read the accounts before the change is held at that point (heldRead), until the
	// change is made and told.
	type heldKey struct{}
	reading, release := make(chan struct{}), make(chan struct{})
	var holdOnce sync.Once
	c.afterAccountsRead = func(ctx context.Context) {
		if ctx.Value(heldKey{}) != nil {
			holdOnce.Do(func() {
				close(reading)
				<-release
			})
		}
	}
	m.imapSynced(c)
	m.decide(c)
	c.RefreshAll(ctx())
	if m.via() != model.MailViaJMAP || !slices.Equal(subjects(m.rows(model.FolderInbox)), []string{"old"}) {
		t.Fatalf("never moved to JMAP: %s, %v", m.via(), subjects(m.rows(model.FolderInbox)))
	}
	passDone := make(chan struct{})
	go func() {
		defer close(passDone)
		c.current(context.WithValue(ctx(), heldKey{}, true))
	}()
	<-reading
	old.DeliverAt("Inbox", msg{subject: "stale", id: "s@example.org"}.bytes(), daysAgo(1))
	inbox := m.folder(model.FolderInbox).ID
	oldSyncer, ok := c.Syncer(m.account.ID)
	if !ok {
		t.Fatal("no syncer")
	}
	refreshed := make(chan struct{})
	go func() {
		defer close(refreshed)
		_ = oldSyncer.SyncFolder(ctx(), inbox)
	}()
	<-numbered
	must(t, m.store.ChangeAccount(ctx(), m.account.ID, func(a model.Account) (model.Account, error) {
		a.User = user
		return a, nil
	}))
	close(written)
	<-refreshed
	if got := subjects(m.rows(model.FolderInbox)); len(got) != 0 {
		t.Fatalf("a refresh of the mailbox the account left wrote into it: %v", got)
	}
	m.start(c)
	must(t, c.AccountsChanged(ctx()))
	wait.Until(t, "the new mailbox's Inbox over JMAP", func() bool {
		return slices.Equal(subjects(m.rows(model.FolderInbox)), []string{"new"}) && m.via() == model.MailViaJMAP
	})
	close(release)
	<-passDone
	// The held pass, ending after the change was settled, leaves the account on the new mailbox.
	if s, ok := c.Syncer(m.account.ID); !ok || s.Account().User != user {
		t.Fatalf("the change made during a pass was lost: the syncer is for %q", s.Account().User)
	}
	// A pass whose accounts keep changing under it past its tries applies none of what it read: it
	// answers what stands, and the next pass applies the list.
	var changes int
	var inside bool
	c.afterAccountsRead = func(ctx context.Context) {
		if inside {
			return
		}
		inside = true
		defer func() { inside = false }()
		changes++
		must(t, m.store.ChangeAccount(ctx, m.account.ID, func(a model.Account) (model.Account, error) {
			a.User = fmt.Sprintf("churn%d@example.org", changes)
			return a, nil
		}))
		c.current(ctx)
	}
	c.current(ctx())
	c.afterAccountsRead = nil
	last := fmt.Sprintf("churn%d@example.org", changes)
	if s, ok := c.Syncer(m.account.ID); !ok || s.Account().User != last {
		t.Fatalf("a pass that ran out of tries put back an old mailbox's syncer: %q, want %q", s.Account().User, last)
	}
}
