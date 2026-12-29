// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"strconv"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/model"
)

// moving is the harness's account over IMAP beside a JMAP fake that takes its password: the same
// server offering both protocols, its mail delivered to both by the test (both).
type moving struct {
	*harness
	srv *jmapserver.Server
}

func newMoving(t *testing.T) *moving {
	t.Helper()
	h := newHarness(t)
	srv := jmapserver.New(t)
	srv.AcceptPassword(imapserver.User, imapserver.Password)
	h.accounts.JMAPHost = func(model.Account) string { return srv.URL() }
	return &moving{harness: h, srv: srv}
}

// both delivers the message to the IMAP folder and the JMAP mailbox, received when its Date says;
// its Email id. A non-empty id is the Email id it gets (the IMAP side's EMAILID).
func (m *moving) both(path, mailbox string, raw []byte, at time.Time, id string) string {
	m.imap.Deliver(raw, path)
	if id != "" {
		return m.srv.DeliverAs(id, mailbox, raw, at)
	}
	return m.srv.DeliverAt(mailbox, raw, at)
}

// row is the folder's row of the subject.
func (m *moving) row(kind model.FolderKind, subject string) model.MessageRow {
	m.t.Helper()
	for _, r := range m.rows(kind) {
		if r.Subject == subject {
			return r
		}
	}
	m.t.Fatalf("no %q in %s", subject, kind)
	return model.MessageRow{}
}

// via is how the account's mail comes now, as the store keeps it.
func (m *moving) via() model.MailVia {
	m.t.Helper()
	a, err := m.store.Account(ctx(), m.account.ID)
	must(m.t, err)
	return a.MailVia
}

// decide is the coordinator's decision of the account's protocol, as at a start.
func (m *moving) decide(c *Coordinator) {
	m.t.Helper()
	must(m.t, c.DecideProtocols(ctx()))
}

// imapSynced brings every folder in over IMAP through the coordinator, keeping them up to date.
func (m *moving) imapSynced(c *Coordinator) {
	m.t.Helper()
	c.RefreshAll(ctx())
	must(m.t, c.LastError(m.account.ID))
}

// email is the JMAP fake's email of the id.
func (m *moving) email(id string) (jmapserver.Email, bool) {
	for _, e := range m.srv.Emails() {
		if e.ID == id {
			return e, true
		}
	}
	return jmapserver.Email{}, false
}

// bigWindow makes a folder of more than n messages large: a coordinator's syncers take n as the
// most messages of a window or a round.
func bigWindow(n int) func(*CoordinatorConfig) {
	return func(cfg *CoordinatorConfig) {
		was := cfg.shape
		cfg.shape = func(c *Config) {
			if was != nil {
				was(c)
			}
			c.jmapWindow = n
		}
	}
}

// tenInBoth delivers ten messages to both protocols' Inbox, a day apart; their subjects.
func (m *moving) tenInBoth() []string {
	var subjects []string
	for i := range 10 {
		subject := "letter " + strconv.Itoa(i)
		at := daysAgo(float64(1 + i))
		m.both("INBOX", "Inbox", msg{subject: subject, id: "l" + strconv.Itoa(i) + "@example.org", date: at}.bytes(), at, "")
		subjects = append(subjects, subject)
	}
	return subjects
}
