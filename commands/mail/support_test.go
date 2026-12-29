// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/commands/transfer"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

var ctx = context.Background()

// base is the synthetic mail's first date; each message is a minute after the one before.
var base = time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)

// fixture is a fake IMAP and SMTP server, one account on them, and the mail commands.
type fixture struct {
	t         *testing.T
	imap      *imapserver.Server
	smtp      *smtpserver.Server
	env       *mailtest.Env
	account   model.Account
	registry  *commands.Registry
	transfers *transfer.Transfers
	sent      int
}

type options struct {
	attachmentLimit int
	locale          string
	// protections are the build's; none is the open build's.
	protections []mailservice.Protection
	// events is told what changes, as the daemon's broadcasts are.
	events mailservice.Events
	// push is told when a folder's alerts change.
	push mailcmd.AlertsTeller
	// searchLimit bounds each account's part of a search on the servers, run out by the test.
	searchLimit *searchLimit
	// limits are the page sizes; zero is today's.
	limits mailcmd.Limits
}

// searchLimit stands for a search's time limit: each account's part is bounded by a context that
// ends with context.DeadlineExceeded, as the limit running out ends it, once the test calls runOut.
type searchLimit struct {
	mu   sync.Mutex
	ends []func()
}

func (l *searchLimit) within(parent context.Context) (context.Context, context.CancelFunc) {
	c := &limitContext{Context: parent, done: make(chan struct{})}
	stop := context.AfterFunc(parent, func() { c.end(parent.Err()) })
	l.mu.Lock()
	l.ends = append(l.ends, func() { c.end(context.DeadlineExceeded) })
	l.mu.Unlock()
	return c, func() {
		stop()
		c.end(context.Canceled)
	}
}

// runOut ends every part's limit asked so far.
func (l *searchLimit) runOut() {
	l.mu.Lock()
	ends := l.ends
	l.ends = nil
	l.mu.Unlock()
	for _, end := range ends {
		end()
	}
}

// limitContext is parent until it ends with its own error: a deadline a test runs out by hand.
type limitContext struct {
	context.Context
	once sync.Once
	mu   sync.Mutex
	err  error
	done chan struct{}
}

func (c *limitContext) end(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.done)
	})
}

func (c *limitContext) Done() <-chan struct{} { return c.done }

func (c *limitContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// locale is the system's locale as a test sets it.
type locale string

func (l locale) Locale() string { return string(l) }

func newFixture(t *testing.T, o ...options) *fixture {
	t.Helper()
	var opts options
	if len(o) > 0 {
		opts = o[0]
	}
	f := &fixture{t: t, imap: imapserver.Start(t, imapserver.Options{}), smtp: smtpserver.Start(t, smtpserver.Options{})}
	for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}} {
		f.imap.AddFolder(folder[0], folder[1])
	}
	f.imap.AddFolder("Archive", `\Archive`)
	mo := mailtest.Options{Protections: opts.protections, Events: opts.events}
	if opts.searchLimit != nil {
		mo.SearchWithin = opts.searchLimit.within
	}
	f.env = mailtest.NewWith(t, mo)
	f.registry = commands.NewRegistry()
	f.transfers = transfer.New()
	deps := mailcmd.Deps{Mail: f.env.Coordinator, AttachmentLimit: opts.attachmentLimit, Locale: locale(opts.locale), Transfers: f.transfers, Limits: opts.limits}
	deps.Notices = f.env.Accounts.Store
	deps.Push = opts.push
	for _, s := range slices.Concat(mailcmd.Read(deps), mailcmd.Lists(deps), mailcmd.Change(deps), mailcmd.Write(deps), mailcmd.Outbox(deps), mailcmd.Notifications(deps), mailcmd.Pictures(deps), mailcmd.Blocks(deps), transfer.Commands(f.transfers)) {
		f.registry.Add(s)
	}
	return f
}

// connect adds the account and brings in what the server holds.
func (f *fixture) connect() {
	f.t.Helper()
	f.account = f.env.AddAccount(f.t, "Göran", imapserver.User, imapserver.Password,
		mailtest.Loopback(f.imap.Host(), f.imap.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()))
}

// letter is a synthetic message.
type letter struct {
	subject, from, to, cc, bcc, body, html, id, inReplyTo string
	attachment                                            string
	// headers are more header lines, as they stand, above the others (as a receiving server adds
	// its own).
	headers []string
	// file is the attachment's bytes; nil is a few of a PDF's.
	file  []byte
	flags []string
	// at is the message's date; zero is a minute after the one before, from base.
	at time.Time
	// small leaves the message as short as it is: it is otherwise padded past the sample a sync
	// takes of its text, so it does not come whole with its summary and its body is fetched when read.
	small bool
}

func (f *fixture) deliver(l letter) {
	f.t.Helper()
	f.deliverTo("INBOX", l)
}

// deliverTo delivers the letter to the folder at path; its uid there.
func (f *fixture) deliverTo(path string, l letter) uint32 {
	f.t.Helper()
	if l.from == "" {
		l.from = "Bo Ek <bo@example.org>"
	}
	if l.to == "" {
		l.to = "Göran <" + imapserver.User + ">"
	}
	if l.body == "" && l.html == "" {
		l.body = "Hello there"
	}
	date := base.Add(time.Duration(f.sent) * time.Minute)
	f.sent++
	if !l.at.IsZero() {
		date = l.at
	}
	head := append(slices.Clone(l.headers), "From: "+l.from, "To: "+l.to, "Subject: "+l.subject,
		"Date: "+date.Format("Mon, 02 Jan 2006 15:04:05 -0700"), "MIME-Version: 1.0")
	if l.cc != "" {
		head = append(head, "Cc: "+l.cc)
	}
	if l.bcc != "" {
		head = append(head, "Bcc: "+l.bcc)
	}
	if l.id != "" {
		head = append(head, "Message-ID: <"+l.id+">")
	}
	if l.inReplyTo != "" {
		head = append(head, "In-Reply-To: <"+l.inReplyTo+">", "References: <"+l.inReplyTo+">")
	}
	var body string
	switch {
	case l.attachment != "":
		head = append(head, `Content-Type: multipart/mixed; boundary="b1"`)
		encoded := "JVBERi0xLjQgc3ludGhldGlj"
		if l.file != nil {
			encoded = base64.StdEncoding.EncodeToString(l.file)
			var lines []string
			for len(encoded) > 76 {
				lines, encoded = append(lines, encoded[:76]), encoded[76:]
			}
			encoded = strings.Join(append(lines, encoded), "\r\n")
		}
		body = "--b1\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + l.body + "\r\n" +
			"--b1\r\nContent-Type: application/pdf; name=\"" + l.attachment + "\"\r\nContent-Disposition: attachment; filename=\"" +
			l.attachment + "\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" + encoded + "\r\n--b1--"
	case l.html != "":
		head = append(head, "Content-Type: text/html; charset=utf-8")
		body = l.html
	default:
		head = append(head, "Content-Type: text/plain; charset=utf-8")
		body = l.body
	}
	raw := []byte(strings.Join(head, "\r\n") + "\r\n\r\n" + body + "\r\n")
	if !l.small {
		raw = append(raw, strings.Repeat("\r\n", 2100)...)
	}
	return f.imap.Deliver(raw, path, l.flags...)
}

// nobody is a sink no one listens on.
type nobody struct{}

func (nobody) Progress(string) {}
func (nobody) Ask(context.Context, protocol.Ask) (protocol.Answer, error) {
	return protocol.Answer{}, errors.New("no one to ask")
}

// run resolves and runs a command as the transport does, after the gate.
func (f *fixture) run(name string, params map[string]string, cursor string) (commands.Result, error) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve(name, params)
	if err != nil {
		return commands.Result{}, err
	}
	return spec.Run(ctx, commands.Request{Params: resolved, Cursor: cursor, Account: resolved["account"]}, nobody{})
}

// runOwners is run on the owner's own connection (the app's).
func (f *fixture) runOwners(name string, params map[string]string) (commands.Result, error) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve(name, params)
	if err != nil {
		return commands.Result{}, err
	}
	return spec.Run(ctx, commands.Request{Params: resolved, Account: resolved["account"], Owner: true}, nobody{})
}

// answer runs a command that must succeed and reads its payload into T.
func answer[T any](f *fixture, name string, params map[string]string, cursor string) (T, commands.Result) {
	f.t.Helper()
	res, err := f.run(name, params, cursor)
	if err != nil {
		f.t.Fatalf("%s: %v", name, err)
	}
	var out T
	b, err := json.Marshal(res.Payload)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := json.Unmarshal(b, &out); err != nil {
		f.t.Fatal(err)
	}
	return out, res
}

// code is the failure code of err; "" when it carries none.
func code(err error) string {
	var fail *commands.Failure
	if errors.As(err, &fail) {
		return fail.Code
	}
	return ""
}

// failedParam is the param err's failure names; "" when it names none.
func failedParam(err error) string {
	var fail *commands.Failure
	if errors.As(err, &fail) {
		return fail.Param
	}
	return ""
}

// search is the subjects and rows a search finds on its first page.
func (f *fixture) search(query string) mailcmd.SearchAnswer {
	f.t.Helper()
	a, _ := answer[mailcmd.SearchAnswer](f, "mail.search", map[string]string{"query": query}, "")
	return a
}

// idOf is the id of the one message with this subject: found by search, or in Junk's list for one
// in Junk, which is never searched.
func (f *fixture) idOf(subject string) string {
	f.t.Helper()
	for _, r := range f.search(fmt.Sprintf("subject:%q", subject)).Messages {
		if r.Subject == subject {
			return r.ID
		}
	}
	for _, r := range f.junkRows() {
		if r.Subject == subject {
			return r.ID
		}
	}
	f.t.Fatalf("no message %q", subject)
	return ""
}

// junkRows is Junk's list, none when the account has no Junk.
func (f *fixture) junkRows() []mailcmd.ListRow {
	f.t.Helper()
	junk, ok := f.env.FolderOf(f.t, f.account.ID, model.FolderJunk)
	if !ok {
		return nil
	}
	res, err := f.run("mail.list", map[string]string{"folder": junk.ID.Wire()}, "")
	if err != nil {
		f.t.Fatal(err)
	}
	b, err := json.Marshal(res.Payload)
	if err != nil {
		f.t.Fatal(err)
	}
	var a mailcmd.ListAnswer
	if err := json.Unmarshal(b, &a); err != nil {
		f.t.Fatal(err)
	}
	return a.Messages
}

func subjectsOf[R mailcmd.Row | mailcmd.ListRow](rows []R) []string {
	out := []string{}
	for _, r := range rows {
		switch r := any(r).(type) {
		case mailcmd.Row:
			out = append(out, r.Subject)
		case mailcmd.ListRow:
			out = append(out, r.Subject)
		}
	}
	return out
}
