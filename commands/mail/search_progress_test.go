// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

// reported is a progress event a command sent with its payload.
type reported struct {
	payload json.RawMessage
}

// reporting is a sink that keeps what a command reports, as a client watching it is sent it.
type reporting struct {
	mu  sync.Mutex
	got []reported
}

func (*reporting) Progress(string) {}
func (*reporting) Ask(context.Context, protocol.Ask) (protocol.Answer, error) {
	return protocol.Answer{}, errors.New("no one to ask")
}

func (r *reporting) Report(_ string, payload any) {
	b, _ := json.Marshal(payload)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, reported{payload: b})
}

func (r *reporting) reports() []reported {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.got)
}

// accountReports are the reports that tell one account done with a search (`account`), in order.
func (r *reporting) accountReports() []reported {
	var out []reported
	for _, g := range r.reports() {
		var told map[string]json.RawMessage
		if json.Unmarshal(g.payload, &told) == nil && told["account"] != nil {
			out = append(out, g)
		}
	}
	return out
}

// searchAnswer is a mail.search result's payload as a client reads it.
func searchAnswer(t *testing.T, res commands.Result) mailcmd.SearchAnswer {
	t.Helper()
	var a mailcmd.SearchAnswer
	b, _ := json.Marshal(res.Payload)
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	return a
}

// addAccount adds an account on a fake IMAP server of its own, with the usual folders, and
// answers it and its server.
func (f *fixture) addAccount(name, address string) (model.Account, *imapserver.Server) {
	f.t.Helper()
	srv := imapserver.Start(f.t, imapserver.Options{})
	for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}} {
		srv.AddFolder(folder[0], folder[1])
	}
	smtp := smtpserver.Start(f.t, smtpserver.Options{})
	a := f.env.AddAccount(f.t, name, address, imapserver.Password,
		mailtest.Loopback(srv.Host(), srv.Port()), mailtest.Loopback(smtp.Host(), smtp.Port()),
		func(a *model.Account) { a.User = imapserver.User })
	return a, srv
}

// runWith runs a command as run does, to sink.
func (f *fixture) runWith(sink commands.Sink, name string, params map[string]string) (commands.Result, error) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve(name, params)
	if err != nil {
		return commands.Result{}, err
	}
	return spec.Run(ctx, commands.Request{Params: resolved, Account: resolved["account"]}, sink)
}

// #170: a search on the servers tells each account's finds as that account answers, so a client
// shows them before a slow account has answered.
func TestASearchOnTheServersTellsEachAccountsFindsAsItAnswers(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Budget fast", from: "Eva <eva@example.org>", at: time.Now().AddDate(-2, 0, 0)})
	f.connect()
	slowIMAP := imapserver.Start(t, imapserver.Options{})
	for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}} {
		slowIMAP.AddFolder(folder[0], folder[1])
	}
	slowIMAP.Deliver([]byte("From: Eva <eva@example.org>\r\nTo: "+imapserver.User+"\r\nSubject: Budget slow\r\n"+
		"Date: "+time.Now().AddDate(-2, 0, 0).Format(time.RFC1123Z)+"\r\n\r\nHello\r\n"), "INBOX")
	slowSMTP := smtpserver.Start(t, smtpserver.Options{})
	slow := f.env.AddAccount(t, "Slow", "slow@example.org", imapserver.Password,
		mailtest.Loopback(slowIMAP.Host(), slowIMAP.Port()), mailtest.Loopback(slowSMTP.Host(), slowSMTP.Port()),
		func(a *model.Account) { a.User = imapserver.User })
	slowIMAP.HoldSearches()

	sink := &reporting{}
	done := make(chan commands.Result, 1)
	go func() {
		res, err := f.runWith(sink, "mail.search", map[string]string{"query": "from:eva", "server": "yes"})
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	// The fast account's finds are told while the slow account's search is still held.
	wait.Until(t, "the fast account's finds told while the slow one's search is held", func() bool {
		return len(sink.accountReports()) == 1
	})
	slowIMAP.ReleaseSearches()
	res := wait.Recv(t, "the search's answer", done)
	got := sink.accountReports()
	if len(got) != 2 {
		t.Fatalf("reported %d accounts, want once for each account", len(got))
	}
	var first, second mailcmd.SearchProgress
	if err := json.Unmarshal(got[0].payload, &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(got[1].payload, &second); err != nil {
		t.Fatal(err)
	}
	if first.Account != string(f.account.ID) || len(first.BroughtIn) != 1 {
		t.Errorf("first told %+v, want the fast account's find", first)
	}
	if second.Account != string(slow.ID) || len(second.BroughtIn) != 1 {
		t.Errorf("then told %+v, want the slow account's find", second)
	}
	var a mailcmd.SearchAnswer
	b, _ := json.Marshal(res.Payload)
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	if want := slices.Concat(first.BroughtIn, second.BroughtIn); !slices.Equal(a.BroughtIn, want) {
		t.Errorf("the answer brought in %v, the accounts told %v", a.BroughtIn, want)
	}
}

// #170: an account that brought nothing in is told too, without brought_in, so a client knows it
// is no longer being asked.
func TestASearchOnTheServersTellsAnAccountThatFoundNothing(t *testing.T) {
	f := newFixture(t)
	f.connect()
	sink := &reporting{}
	if _, err := f.runWith(sink, "mail.search", map[string]string{"query": "from:nobody", "server": "yes"}); err != nil {
		t.Fatal(err)
	}
	got := sink.accountReports()
	if len(got) != 1 {
		t.Fatalf("reported %d accounts, want once", len(got))
	}
	var told map[string]json.RawMessage
	if err := json.Unmarshal(got[0].payload, &told); err != nil {
		t.Fatal(err)
	}
	if string(told["account"]) != `"`+string(f.account.ID)+`"` {
		t.Errorf("told %s", got[0].payload)
	}
	if _, ok := told["brought_in"]; ok {
		t.Errorf("told %s, want no brought_in", got[0].payload)
	}
}

// #170: before it asks, a search on the servers tells the accounts it asks (`accounts`), so a
// client names only those as still searched: one its account: leaves out is not among them.
func TestASearchOnTheServersFirstTellsTheAccountsItAsks(t *testing.T) {
	f := newFixture(t)
	f.connect()
	other, _ := f.addAccount("Other", "other@example.org")
	for _, c := range []struct {
		query string
		want  []string
	}{
		{"from:nobody", []string{string(f.account.ID), string(other.ID)}},
		{"from:nobody account:other@example.org", []string{string(other.ID)}},
	} {
		sink := &reporting{}
		if _, err := f.runWith(sink, "mail.search", map[string]string{"query": c.query, "server": "yes"}); err != nil {
			t.Fatal(err)
		}
		got := sink.reports()
		if len(got) == 0 {
			t.Fatalf("%q: reported nothing", c.query)
		}
		var first mailcmd.SearchAsking
		if err := json.Unmarshal(got[0].payload, &first); err != nil {
			t.Fatal(err)
		}
		slices.Sort(first.Accounts)
		want := slices.Sorted(slices.Values(c.want))
		if !slices.Equal(first.Accounts, want) {
			t.Errorf("%q: first told %s, want accounts %v", c.query, got[0].payload, want)
		}
		if n := len(sink.accountReports()); n != len(want) {
			t.Errorf("%q: told %d accounts done, want %d", c.query, n, len(want))
		}
	}
}

// #170: an account whose server fails the search is named in the answer's failed, not in
// timed_out, so a client tells the owner it could not be searched.
func TestASearchOnTheServersNamesTheAccountsThatFailed(t *testing.T) {
	f := newFixture(t)
	f.connect()
	broken, srv := f.addAccount("Broken", "broken@example.org")
	srv.Stop()
	res, err := f.runWith(&reporting{}, "mail.search", map[string]string{"query": "from:nobody", "server": "yes"})
	if err != nil {
		t.Fatal(err)
	}
	a := searchAnswer(t, res)
	if !slices.Equal(a.Failed, []string{string(broken.ID)}) {
		t.Errorf("failed %v, want %v", a.Failed, broken.ID)
	}
	if len(a.TimedOut) != 0 {
		t.Errorf("timed out %v", a.TimedOut)
	}
}

// A search on the servers tells the page held here before any server has answered, so a client
// shows it at once; the server's finds follow, and the answer holds both.
func TestSearchGivesLocalHitsFirst(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Budget now", from: "Eva <eva@example.org>"})
	f.deliver(letter{subject: "Budget long ago", from: "Eva <eva@example.org>", at: time.Now().AddDate(-2, 0, 0)})
	f.connect()
	f.imap.HoldSearches()
	sink := &reporting{}
	done := make(chan commands.Result, 1)
	go func() {
		res, err := f.runWith(sink, "mail.search", map[string]string{"query": "from:eva", "server": "yes"})
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	// The page held here is told while the server's search is still held.
	var local *mailcmd.SearchLocal
	wait.Until(t, "the page held here told while the server's search is held", func() bool {
		for _, r := range sink.reports() {
			var page mailcmd.SearchLocal
			if json.Unmarshal(r.payload, &page) == nil && page.Messages != nil {
				local = &page
				return true
			}
		}
		return false
	})
	f.imap.ReleaseSearches()
	res := wait.Recv(t, "the search's answer", done)
	if got := subjectsOf(local.Messages); !slices.Equal(got, []string{"Budget now"}) {
		t.Errorf("told %v first, want what is held", got)
	}
	if got := subjectsOf(searchAnswer(t, res).Messages); !slices.Equal(got, []string{"Budget now", "Budget long ago"}) {
		t.Errorf("answered %v", got)
	}
}

// A conversation read tells the messages held before the bodies of the others come, so a client
// shows them at once; the answer holds every message, oldest first.
func TestAConversationReadTellsTheHeldFirst(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Plans", id: "plans-1@example.org", body: "First"})
	f.deliver(letter{subject: "Re: Plans", id: "plans-2@example.org", inReplyTo: "plans-1@example.org", body: "Second"})
	f.deliver(letter{subject: "Re: Plans", id: "plans-3@example.org", inReplyTo: "plans-2@example.org", body: "Third"})
	f.connect()
	rows := f.search("plans").Messages
	if len(rows) != 3 {
		t.Fatalf("rows %+v", rows)
	}
	first := rows[len(rows)-1]
	answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": first.ID}, "")
	f.imap.HoldBodies()
	sink := &reporting{}
	done := make(chan commands.Result, 1)
	go func() {
		res, err := f.runWith(sink, "mail.read", map[string]string{"thread": first.Thread})
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	t.Cleanup(f.imap.ReleaseBodies)
	var held mailcmd.ReadAnswer
	wait.Until(t, "the message held told while the others' bodies are on their way", func() bool {
		for _, r := range sink.reports() {
			_ = json.Unmarshal(r.payload, &held)
		}
		return len(held.Messages) > 0
	})
	if len(held.Messages) != 1 || held.Messages[0].ID != first.ID || strings.TrimSpace(held.Messages[0].Text) != "First" {
		t.Errorf("told %+v first, want the message held", held.Messages)
	}
	f.imap.ReleaseBodies()
	var a mailcmd.ReadAnswer
	b, _ := json.Marshal(wait.Recv(t, "the read's answer", done).Payload)
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, m := range a.Messages {
		texts = append(texts, strings.TrimSpace(m.Text))
	}
	if !slices.Equal(texts, []string{"First", "Second", "Third"}) {
		t.Errorf("answered %q", texts)
	}
}

// progressCount is a sink that counts what a command says while it runs.
type progressCount struct {
	reporting
	said int
}

func (p *progressCount) Progress(string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.said++
}

// An attachment of a message whose body is not held says, before its answer, that it is being
// fetched, so a client shows it at once; one held says nothing and answers.
func TestAnAttachmentFetchedSaysSoFirst(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Report", attachment: "numbers.pdf"})
	f.connect()
	id := f.search("report").Messages[0].ID
	params := map[string]string{"id": id, "index": "0"}
	fetching := &progressCount{}
	if _, err := f.runWith(fetching, "mail.attachment", params); err != nil {
		t.Fatal(err)
	}
	if fetching.said == 0 {
		t.Error("an attachment fetched from the server said nothing before its answer")
	}
	held := &progressCount{}
	if _, err := f.runWith(held, "mail.attachment", params); err != nil {
		t.Fatal(err)
	}
	if held.said != 0 {
		t.Errorf("an attachment held said %d things before its answer", held.said)
	}
}

// An attached message of a message whose body is not held says it is being fetched before its
// answer, and is read from the body fetched; one held says nothing.
func TestAnAttachedMessageFetchedSaysSoFirst(t *testing.T) {
	f := newFixture(t)
	// Past what a sync keeps of a body, as letter pads it.
	f.imap.Deliver(append(forwardWithMessage("The calendar"), strings.Repeat("\r\n", 2100)...), "INBOX")
	f.connect()
	params := map[string]string{"id": f.idOf("Fwd: calendar"), "index": "0"}
	fetching := &progressCount{}
	res, err := f.runWith(fetching, "mail.attached", params)
	if err != nil {
		t.Fatal(err)
	}
	if fetching.said == 0 {
		t.Error("an attached message fetched from the server said nothing before its answer")
	}
	if a, ok := res.Payload.(mailcmd.ReadAnswer); !ok || len(a.Messages) != 1 || a.Messages[0].Subject != "The calendar" {
		t.Errorf("answer %+v", res.Payload)
	}
	held := &progressCount{}
	if _, err := f.runWith(held, "mail.attached", params); err != nil {
		t.Fatal(err)
	}
	if held.said != 0 {
		t.Errorf("an attached message held said %d things before its answer", held.said)
	}
}

// A message whose body is not held is told at once as its row, while its body is on its way, and
// answered with the body.
func TestAMessageNotHeldReportsItsRowFirst(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Report", from: "Eva Berg <eva@example.org>", body: "The numbers are in."})
	f.connect()
	id := f.idOf("Report")
	mid, _ := model.ParseMessageID(id)
	f.imap.HoldBodies()
	t.Cleanup(f.imap.ReleaseBodies)
	if f.env.HasBody(t, mid) {
		t.Fatal("the body is held before it is read")
	}
	sink := &reporting{}
	done := make(chan commands.Result, 1)
	go func() {
		res, err := f.runWith(sink, "mail.read", map[string]string{"id": id})
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	var told mailcmd.ReadAnswer
	wait.Until(t, "the row told while the body is on its way", func() bool {
		for _, r := range sink.reports() {
			_ = json.Unmarshal(r.payload, &told)
		}
		return len(told.Messages) > 0
	})
	if len(told.Messages) != 1 || told.Messages[0].ID != id || told.Messages[0].Subject != "Report" || told.Messages[0].Text != "" {
		t.Errorf("told %+v, want the row without its body", told.Messages)
	}
	f.imap.ReleaseBodies()
	var a mailcmd.ReadAnswer
	b, _ := json.Marshal(wait.Recv(t, "the read's answer", done).Payload)
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	if len(a.Messages) != 1 || strings.TrimSpace(a.Messages[0].Text) != "The numbers are in." {
		t.Errorf("answered %+v", a.Messages)
	}
}
