// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"encoding/base64"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/jmapserver"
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
func (j *jmapMail) own() *JMAPSyncer { return j.ownWith(nil) }

// ownWith is own with its Config shaped by shape (the seams a test sets small); nil shapes nothing.
func (j *jmapMail) ownWith(shape func(*Config)) *JMAPSyncer {
	cfg := Config{Account: j.account, Store: j.store, Accounts: j.accounts, Lock: j.lock,
		Now: func() time.Time { return fixedNow }, Journal: j.journal}
	if shape != nil {
		shape(&cfg)
	}
	s := NewJMAPSyncer(cfg)
	j.t.Cleanup(s.Retire)
	return s
}

// synced is a syncer that has read the folders and synced the Inbox.
func (j *jmapMail) synced() *JMAPSyncer { return j.syncedWith(nil) }

// syncedWith is synced on a syncer made by ownWith.
func (j *jmapMail) syncedWith(shape func(*Config)) *JMAPSyncer {
	j.t.Helper()
	s := j.ownWith(shape)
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
