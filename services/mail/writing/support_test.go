// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// The engine's store is what Compose reads in the daemon.
var _ Store = (*store.Store)(nil)

// originalDate is when the tests' originals were sent: 15 January 2027, 08:00 UTC.
var originalDate = time.Unix(1_800_000_000, 0).UTC()

// testNow is the tests' clock.
var testNow = time.Unix(1_800_100_000, 0).UTC()

// box is an in-memory store of accounts, messages and bodies.
type box struct {
	t        *testing.T
	accounts []model.Account
	rows     map[model.MessageID]model.MessageRow
	bodies   map[model.MessageID][]byte
	next     model.MessageID
	// fetched are the messages whose body was asked for; fetch, when set, is what a fetch does.
	fetched []model.MessageID
	fetch   func(model.MessageID) error
	// protections are what each message was asked to be sent with.
	protections map[model.MessageID]*model.ProtectionRequirement
}

func newBox(t *testing.T) *box {
	return &box{t: t, rows: map[model.MessageID]model.MessageRow{}, bodies: map[model.MessageID][]byte{}}
}

func (b *box) Message(_ context.Context, id model.MessageID) (model.MessageRow, error) {
	r, ok := b.rows[id]
	if !ok {
		return model.MessageRow{}, store.ErrNoSuchMessage
	}
	return r, nil
}

func (b *box) Body(_ context.Context, id model.MessageID) ([]byte, error) {
	if _, ok := b.rows[id]; !ok {
		return nil, store.ErrNoSuchMessage
	}
	return b.bodies[id], nil
}

func (b *box) Accounts(context.Context) ([]model.Account, error) { return b.accounts, nil }

func (b *box) Protection(_ context.Context, id model.MessageID) (*model.ProtectionRequirement, error) {
	if _, ok := b.rows[id]; !ok {
		return nil, store.ErrNoSuchMessage
	}
	return b.protections[id], nil
}

// addAccount adds an account on example.org's servers, with a signature.
func (b *box) addAccount(email, signature string) model.Account {
	ep := model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
	a := model.NewAccount(model.NewAccountID(), email, ep, ep)
	a.Signature = signature
	a.SortOrder = len(b.accounts)
	b.accounts = append(b.accounts, a)
	return a
}

// add keeps a message in the account, its row read from raw's headers; withBody false keeps the
// row alone (a body not fetched), its preview "preview N".
func (b *box) add(a model.Account, raw []byte, withBody bool) model.MessageID {
	b.next++
	m, err := mime.ParseHeaders(raw, mime.DefaultLimits())
	if err != nil {
		b.t.Fatalf("a test's own message does not parse: %v", err)
	}
	row := model.MessageRow{ID: b.next, Account: a.ID, Folder: 1, UID: uint32(b.next), Thread: "t" + model.ThreadID(m.MessageID),
		Subject: m.Subject, Preview: "preview " + strings.Repeat("x", int(b.next)), Date: m.Date, HasBody: withBody,
		MessageIDHeader: m.MessageID}
	if len(m.From) > 0 {
		row.From = model.Address{Name: m.From[0].Name, Email: m.From[0].Email}
	}
	for _, x := range m.To {
		row.To = append(row.To, model.Address{Name: x.Name, Email: x.Email})
	}
	for _, x := range m.Cc {
		row.Cc = append(row.Cc, model.Address{Name: x.Name, Email: x.Email})
	}
	b.rows[b.next] = row
	if withBody {
		b.bodies[b.next] = raw
	}
	return b.next
}

func (b *box) deps() Deps {
	return Deps{
		Store: b,
		FetchBody: func(_ context.Context, id model.MessageID) error {
			b.fetched = append(b.fetched, id)
			if b.fetch != nil {
				return b.fetch(id)
			}
			return nil
		},
		Now:      func() time.Time { return testNow },
		Location: time.UTC,
	}
}

func addr(email string) mime.Address { return mime.Address{Email: email} }

func addrs(list ...string) []mime.Address {
	var out []mime.Address
	for _, e := range list {
		out = append(out, addr(e))
	}
	return out
}

// written is a message as another client wrote it.
func written(t *testing.T, m mime.Outgoing) []byte {
	t.Helper()
	if m.Date.IsZero() {
		m.Date = originalDate
	}
	if m.MessageID == "" {
		m.MessageID = "orig@example.org"
	}
	if m.Subject == "" {
		m.Subject = "Plan"
	}
	raw, err := mime.Write(m, true)
	if err != nil {
		t.Fatalf("writing the original: %v", err)
	}
	return raw
}

// textMail is a message from Bo to Anna with a subject and text.
func textMail(t *testing.T, subject, text string) []byte {
	return written(t, mime.Outgoing{From: mime.Address{Name: "Bo", Email: "bo@example.org"},
		To: addrs("anna@example.org"), Subject: subject, TextBody: text, MessageID: "m@example.org"})
}

// mailWith is a message with the given recipients and an optional Reply-To.
func mailWith(t *testing.T, from string, to, cc, replyTo []string) []byte {
	raw := written(t, mime.Outgoing{From: addr(from), To: addrs(to...), Cc: addrs(cc...), TextBody: "Original text"})
	if len(replyTo) > 0 {
		raw = append([]byte("Reply-To: "+strings.Join(replyTo, ", ")+"\r\n"), raw...)
	}
	return raw
}

// htmlMail is an HTML message from Bo to Anna with the given parts.
func htmlMail(t *testing.T, html string, parts ...mime.Attachment) []byte {
	return written(t, mime.Outgoing{From: addr("bo@example.org"), To: addrs("anna@example.org"), Subject: "Bild",
		TextBody: "Hej Anna", HTMLBody: html, Attachments: parts, MessageID: "html@example.org"})
}

// htmlOnlyMail is an HTML message from Bo to Anna with no text part.
func htmlOnlyMail(html string) []byte {
	return []byte("From: bo@example.org\r\nTo: anna@example.org\r\nSubject: Lista\r\nMessage-ID: <list@example.org>\r\n" +
		"Date: Fri, 15 Jan 2027 08:00:00 +0000\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + html + "\r\n")
}

func compose(t *testing.T, b *box, r Request) Draft {
	t.Helper()
	d, err := Compose(context.Background(), b.deps(), r)
	if err != nil {
		t.Fatalf("compose %+v: %v", r.Kind, err)
	}
	return d
}

func parsed(t *testing.T, d Draft) mime.Message {
	t.Helper()
	m, err := mime.Parse(d.Raw, mime.DefaultLimits())
	if err != nil {
		t.Fatalf("the draft does not parse: %v", err)
	}
	return m
}

func emails(list []mime.Address) []string {
	out := []string{}
	for _, a := range list {
		out = append(out, a.Email)
	}
	return out
}

func modelEmails(list []model.Address) []string {
	out := []string{}
	for _, a := range list {
		out = append(out, a.Email)
	}
	return out
}
