// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// graphMail is the mail harness's account as a Graph account on a fake Graph, its token held
// with the scopes given, its syncer the coordinator's.
type graphMail struct {
	*harness
	graph   *graphserver.Server
	tokens  *accounts.Tokens
	c       *Coordinator
	r       *recorder
	folders map[string]string
}

// mailConsent is what an account that consented to Graph mail was granted.
var mailConsent = []string{"https://graph.microsoft.com/Mail.ReadWrite", "https://graph.microsoft.com/Mail.Send",
	"https://graph.microsoft.com/Calendars.ReadWrite", "offline_access"}

func newGraphMail(t testing.TB, scopes ...string) *graphMail {
	t.Helper()
	if scopes == nil {
		scopes = mailConsent
	}
	return graphOn(t, newHarness(t), scopes)
}

// graphOn moves the harness's account to Graph mail with the scopes granted.
func graphOn(t testing.TB, h *harness, scopes []string) *graphMail {
	t.Helper()
	return graphOnWith(t, h, scopes, func(tokens *accounts.Tokens) accounts.Provider { return tokenProvider{tokens: tokens} })
}

// graphOnWith is graphOn with the account's provider made from its tokens.
func graphOnWith(t testing.TB, h *harness, scopes []string, provider func(*accounts.Tokens) accounts.Provider) *graphMail {
	t.Helper()
	g := &graphMail{harness: h, graph: graphserver.Start(t), folders: map[string]string{}}
	// Signed in: a refresh token kept, its renewals granted what the token held was.
	g.tokens = &accounts.Tokens{Secrets: h.secrets, Refresher: renewsWith{scopes: scopes}}
	must(t, h.secrets.Set(accounts.RefreshKey(h.account.ID), model.NewSecret("refresh-1")))
	h.accounts.Providers.Register(provider(g.tokens))
	h.account.Auth, h.account.Provider, h.account.MailVia = model.AuthOAuth, oauthProvider, model.MailViaGraph
	must(t, h.store.SaveAccount(ctx(), h.account))
	g.tokens.Hold(h.account.ID, accounts.ResourceGraph, oauth.Tokens{Access: model.NewSecret("graph-access"),
		Expires: time.Now().Add(time.Hour), Scopes: scopes})
	for _, f := range []graphserver.MailFolder{
		{Name: "Inbox", WellKnown: "inbox"}, {Name: "Sent Items", WellKnown: "sentitems"},
		{Name: "Drafts", WellKnown: "drafts"}, {Name: "Deleted Items", WellKnown: "deleteditems"},
		{Name: "Junk Email", WellKnown: "junkemail"}, {Name: "Archive", WellKnown: "archive"},
		{Name: "Outbox", WellKnown: "outbox"},
	} {
		g.folders[f.WellKnown] = g.graph.AddMailFolder(f)
	}
	g.c, g.r = h.coordinator(func(cfg *CoordinatorConfig) {
		cfg.GraphBase = func(model.Account) string { return g.graph.URL }
	})
	must(t, g.c.AccountsChanged(ctx()))
	return g
}

// syncer is the coordinator's syncer of the account.
func (g *graphMail) syncer() mailSyncer {
	g.t.Helper()
	s, ok := g.c.Syncer(g.account.ID)
	if !ok {
		g.t.Fatal("the account has no syncer")
	}
	return s
}

// own is a syncer of the account outside the coordinator, told each change.
func (g *graphMail) own(changes func(Change)) *GraphSyncer {
	s := NewGraphSyncer(Config{Account: g.account, Store: g.store, Accounts: g.accounts, Lock: g.lock,
		Now: func() time.Time { return fixedNow }, Changes: changes}, g.graph.URL)
	g.t.Cleanup(s.Retire)
	return s
}

// sync reads the folders and syncs the folder of kind.
func (g *graphMail) sync(s mailSyncer, kind model.FolderKind) {
	g.t.Helper()
	must(g.t, s.SyncFolders(ctx()))
	must(g.t, s.SyncFolder(ctx(), g.folder(kind).ID))
}

// other is a client of the fake as another of the owner's apps.
func (g *graphMail) other() *graph.Client {
	g.t.Helper()
	c, err := graph.NewClient(g.graph.URL, func(context.Context) (model.Secret, error) {
		return model.NewSecret("graph-access"), nil
	}, nil)
	must(g.t, err)
	return c
}

// message is a message from ann to the owner received at, with its headers.
func (g *graphMail) message(subject string, at time.Time, extra ...[2]string) graphserver.MailMessage {
	id := "<" + strings.ReplaceAll(strings.ToLower(subject), " ", "-") + "@example.org>"
	headers := [][2]string{{"From", "Ann <ann@example.org>"}, {"To", g.account.Email}, {"Subject", subject},
		{"Date", at.Format(time.RFC1123Z)}, {"Message-ID", id}}
	return graphserver.MailMessage{Subject: subject, From: "ann@example.org", To: []string{g.account.Email},
		InternetMessageID: id, Received: at, Preview: "about " + subject, Headers: append(headers, extra...)}
}

// refreshed runs one refresh of the account through the coordinator and is how it went.
func (g *graphMail) refreshed() AccountRefresh {
	g.t.Helper()
	must(g.t, g.c.StartPaused(ctx()))
	r, err := g.c.RefreshAccount(ctx(), g.account.ID, time.Now().Add(time.Minute))
	must(g.t, err)
	return r
}

// renewsWith is a refresher whose every renewal is granted scopes.
type renewsWith struct{ scopes []string }

func (r renewsWith) Refresh(context.Context, model.Secret, accounts.Resource) (oauth.Tokens, error) {
	return oauth.Tokens{Access: model.NewSecret("graph-access-renewed"), Refresh: model.NewSecret("refresh-2"),
		Expires: time.Now().Add(time.Hour), Scopes: r.scopes}, nil
}

// subjectsIn is the subjects of the folder's numbered rows, sorted.
func (g *graphMail) subjectsIn(folder model.FolderID) []string {
	g.t.Helper()
	return sortedSubjects(g.rowsIn(folder))
}

// folderNamed is the account's folder with the name.
func (g *graphMail) folderNamed(name string) model.Folder {
	g.t.Helper()
	folders, err := g.store.Folders(ctx(), g.account.ID)
	must(g.t, err)
	for _, f := range folders {
		if f.Name == name {
			return f
		}
	}
	g.t.Fatalf("no folder named %s", name)
	return model.Folder{}
}

// countedRenewals is a refresher granted scopes that counts its renewals.
type countedRenewals struct {
	scopes []string
	n      *atomic.Int32
}

func (r countedRenewals) Refresh(ctx context.Context, refresh model.Secret, res accounts.Resource) (oauth.Tokens, error) {
	r.n.Add(1)
	return renewsWith{scopes: r.scopes}.Refresh(ctx, refresh, res)
}

// queueOn is a Graph syncer of the account carrying ps, its folders read.
func (g *graphMail) queueOn(ps *Protections) *GraphSyncer {
	g.t.Helper()
	s := NewGraphSyncer(Config{Account: g.account, Store: g.store, Accounts: g.accounts, Lock: g.lock,
		Now: func() time.Time { return fixedNow }, Journal: g.journal, Protections: ps}, g.graph.URL)
	g.t.Cleanup(s.Retire)
	must(g.t, s.SyncFolders(ctx()))
	return s
}

// inboxMessage is a message Graph has in the Inbox, synced: its Graph id and its row.
func (g *graphMail) inboxMessage(s *GraphSyncer, subject string) (string, model.MessageID) {
	g.t.Helper()
	gid := g.graph.PutMail(g.folders["inbox"], g.message(subject, fixedNow.Add(-time.Hour)))
	must(g.t, s.SyncFolder(ctx(), g.folder(model.FolderInbox).ID))
	for _, r := range g.rows(model.FolderInbox) {
		if r.Subject == subject {
			return gid, r.ID
		}
	}
	g.t.Fatalf("%s not synced", subject)
	return "", 0
}

// folderOf is the Graph folder the message is in, "" when Graph has it nowhere.
func (g *graphMail) folderOf(gid string) string {
	g.t.Helper()
	state, _, err := g.other().MailState(ctx(), []string{gid})
	must(g.t, err)
	return state[gid].FolderID
}

// withMessageID is the Graph ids of the folder's messages with the Message-ID.
func (g *graphMail) withMessageID(folder, messageID string) []string {
	g.t.Helper()
	found, err := g.other().MailWithMessageID(ctx(), folder, messageID)
	must(g.t, err)
	return found
}

// sentMIME is each MIME message Graph was given to send.
func (g *graphMail) sentMIME() []mime.Message {
	g.t.Helper()
	var out []mime.Message
	for _, s := range g.graph.Sent() {
		if s.MIME == nil {
			continue
		}
		m, err := mime.ParseHeaders(s.MIME, mime.DefaultLimits())
		must(g.t, err)
		out = append(out, m)
	}
	return out
}

func emails(list []mime.Address) []string {
	out := []string{}
	for _, a := range list {
		out = append(out, strings.ToLower(a.Email))
	}
	slices.Sort(out)
	return out
}

func (g *graphMail) noneQueued() {
	g.t.Helper()
	if p := g.pending(); len(p) != 0 {
		g.t.Fatalf("still queued %+v", p)
	}
}

// graphFolderNames is the names of Graph's folders at the top of the mailbox.
func (g *graphMail) graphFolderNames() []string {
	g.t.Helper()
	listed, err := g.other().MailFolders(ctx())
	must(g.t, err)
	var out []string
	for _, f := range listed {
		if f.ParentID == "" {
			out = append(out, f.DisplayName)
		}
	}
	return out
}

// protectedWire is a protected message's wire: To Bo, Cc Cy, its top level encrypted.
var protectedWire = []byte("From: jk@example.org\r\nTo: bo@example.org\r\nCc: cy@example.org\r\nSubject: ...\r\n" +
	"Message-ID: <draft1@example.org>\r\n" +
	"Content-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=\"b\"\r\n\r\n" +
	"--b\r\nContent-Type: application/pgp-encrypted\r\n\r\nVersion: 1\r\n" +
	"--b\r\nContent-Type: application/octet-stream\r\n\r\n-----BEGIN-----\r\n--b--\r\n")

var encrypted = &model.ProtectionRequirement{Protection: "test", Kind: model.ProtectEncrypt}

// uploads is a test client that carries what is sent to Microsoft's upload host to the fake.
func (g *graphMail) uploads(s *GraphSyncer) {
	g.graph.UploadsOn("outlook.office.com")
	fake := strings.TrimSuffix(strings.TrimPrefix(g.graph.URL, "http://"), "/v1.0/")
	s.http = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "outlook.office.com" {
			r = r.Clone(r.Context())
			r.URL.Scheme, r.URL.Host, r.Host = "http", fake, fake
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// largeDraft is a plain draft (To Bo, Bcc Dee) with an attachment past Graph's MIME limit, its
// Message-ID large1@example.org or the one given.
func (g *graphMail) largeDraft(file []byte, messageID ...string) model.MessageID {
	g.t.Helper()
	header := "large1@example.org"
	if len(messageID) > 0 {
		header = messageID[0]
	}
	b, err := mime.Write(mime.Outgoing{From: mime.Address{Email: "jk@example.org"},
		To: []mime.Address{{Email: "bo@example.org"}}, Bcc: []mime.Address{{Email: "dee@example.org"}},
		Subject: "Photos", TextBody: "Attached", Date: fixedNow, MessageID: header,
		Attachments: []mime.Attachment{{Filename: "photos.zip", MIMEType: "application/zip", Data: file}}}, true)
	must(g.t, err)
	return g.localDraft(0, b, header)
}

// inlineFake is a fake protection that also makes its message inline (InlineProtection): inline,
// or failure; cancel, when set, is called first (a run stopped meanwhile).
type inlineFake struct {
	*fakeProtection
	inline  mime.Outgoing
	failure error
	cancel  func()
	asked   []mime.Outgoing
}

func (f *inlineFake) ProtectInline(_ context.Context, _ model.Account, r Request) (mime.Outgoing, error) {
	f.asked = append(f.asked, r.Message)
	if f.cancel != nil {
		f.cancel()
	}
	if f.failure != nil {
		return mime.Outgoing{}, f.failure
	}
	return f.inline, nil
}

// largeInline is an inlineFake for a protected message too large for one MIME request, its inline
// form a text and file.
func largeInline() *inlineFake {
	large := append(bytes.Clone(protectedWire), bytes.Repeat([]byte("A"), 3_500_000)...)
	return &inlineFake{fakeProtection: sealed(Submission{Wire: large, Recipients: []string{"bo@example.org", "cy@example.org"}}),
		inline: mime.Outgoing{From: mime.Address{Email: "jk@example.org"}, To: []mime.Address{{Email: "bo@example.org"}},
			Cc: []mime.Address{{Email: "cy@example.org"}}, Subject: "...", TextBody: "-----BEGIN PGP MESSAGE-----", Date: fixedNow,
			Attachments: []mime.Attachment{{Filename: "report.pdf.pgp", MIMEType: "application/octet-stream",
				Data: bytes.Repeat([]byte("0123456789abcdef"), 3_300_000/16)}}}}
}

// clocked is a Graph syncer of the account on a clock the test moves, its folders read.
func (g *graphMail) clocked(now *time.Time) *GraphSyncer { return g.clockedWith(now, nil) }

// clockedWith is clocked with its Config shaped by shape (the seams a test sets small); nil shapes nothing.
func (g *graphMail) clockedWith(now *time.Time, shape func(*Config)) *GraphSyncer {
	g.t.Helper()
	cfg := Config{Account: g.account, Store: g.store, Accounts: g.accounts, Lock: g.lock,
		Now: func() time.Time { return *now }, Journal: g.journal}
	if shape != nil {
		shape(&cfg)
	}
	s := NewGraphSyncer(cfg, g.graph.URL)
	g.t.Cleanup(s.Retire)
	must(g.t, s.SyncFolders(ctx()))
	return s
}

// draftsMade is how many drafts were made as JSON.
func (g *graphMail) draftsMade() int {
	n := 0
	for _, r := range g.graph.Requests() {
		if path, _, _ := strings.Cut(r.Path, "?"); r.Method == http.MethodPost && path == "/v1.0/me/messages" {
			n++
		}
	}
	return n
}

// answersFirst has the syncer's requests answer picks answered by it, never reaching Graph; the
// rest go on as before.
func answersFirst(s *GraphSyncer, answer func(*http.Request) *http.Response) {
	inner := http.DefaultTransport
	if s.http != nil && s.http.Transport != nil {
		inner = s.http.Transport
	}
	s.http = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if a := answer(r); a != nil {
			return a, nil
		}
		return inner.RoundTrip(r)
	})}
}

// throttled is a 429 answer to r, with the Retry-After given ("" for none).
func throttled(r *http.Request, retryAfter string) *http.Response {
	h := http.Header{}
	if retryAfter != "" {
		h.Set("Retry-After", retryAfter)
	}
	return &http.Response{StatusCode: http.StatusTooManyRequests, Header: h, Body: http.NoBody, Request: r}
}

// isSend is whether r is a send: sendMail, or a draft's send.
func isSend(r *http.Request) bool {
	return r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/sendMail") || strings.HasSuffix(r.URL.Path, "/send"))
}

// advancesOnSend has the clock move on by d whenever a send reaches Graph, as in a long run.
func (g *graphMail) advancesOnSend(s *GraphSyncer, now *time.Time, d time.Duration) {
	s.http = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/sendMail") || strings.HasSuffix(r.URL.Path, "/send")) {
			*now = now.Add(d)
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
}

// stopsAfterSend has stop called once a send's answer is back, as a runner stopped meanwhile;
// bounded is false once a delete after it carries no end within graph.CleanupLimit, and deleted
// counts those deletes.
func stopsAfterSend(s *GraphSyncer, stop context.CancelFunc, bounded *bool, deleted *int) {
	inner := s.http.Transport
	s.http = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodDelete {
			*deleted++
			if r.Context().Err() != nil {
				*bounded = false
			}
			// The cleanup's deadline was set at most CleanupLimit from a moment before this one,
			// read from the same wall clock: it can never lie further out than CleanupLimit from now.
			if at, ok := r.Context().Deadline(); !ok || at.After(time.Now().Add(graph.CleanupLimit)) {
				*bounded = false
			}
		}
		resp, err := inner.RoundTrip(r)
		if isSend(r) {
			stop()
		}
		return resp, err
	})}
}

// messageIn is a message Graph has in the well-known folder, synced: its Graph id and its row.
func (g *graphMail) messageIn(s *GraphSyncer, wellKnown, subject string) (string, model.MessageID) {
	g.t.Helper()
	if wellKnown == "inbox" {
		return g.inboxMessage(s, subject)
	}
	gid := g.graph.PutMail(g.folders[wellKnown], g.message(subject, fixedNow))
	kind := model.FolderJunk
	must(g.t, s.SyncFolder(ctx(), g.folder(kind).ID))
	for _, r := range g.rows(kind) {
		if r.Subject == subject {
			return gid, r.ID
		}
	}
	g.t.Fatalf("%s not synced", subject)
	return "", 0
}

// submittingProvider is the tests' OAuth provider with SMTP submission beside its Graph mail, as
// Microsoft's is.
type submittingProvider struct{ tokenProvider }

func (submittingProvider) OAuth() oauth.Client { return oauth.Client{} }

func (submittingProvider) Servers() accounts.Servers { return accounts.Servers{} }

func (submittingProvider) Scopes(r accounts.Resource) []string {
	if r == accounts.ResourceSubmission {
		return []string{"offline_access", "https://mail.example.org/smtp.send"}
	}
	return []string{"offline_access", "https://graph.example.org/all"}
}

// submissionToken is the account's submission access token the fake SMTP server takes.
const submissionToken = "submission-access"

// graphSubmitting is a Graph mail account whose provider has SMTP submission, its submission
// token held and taken by the harness's SMTP server (o its options).
func graphSubmitting(t *testing.T, o smtpserver.Options) *graphMail {
	t.Helper()
	g := graphOnWith(t, newHarness(t, harnessOptions{smtp: o}), mailConsent, func(tokens *accounts.Tokens) accounts.Provider {
		return submittingProvider{tokenProvider{tokens: tokens}}
	})
	g.tokens.Hold(g.account.ID, accounts.ResourceSubmission, oauth.Tokens{Access: model.NewSecret(submissionToken),
		Expires: time.Now().Add(time.Hour)})
	g.smtp.AcceptToken(submissionToken, g.account.User)
	return g
}

// largeProtected is a protection sealing one submission too large for Graph's one MIME request,
// with no inline form (as S/MIME), its body base64 lines.
func largeProtected() ([]byte, *Protections) {
	large := append(bytes.Clone(protectedWire), bytes.Repeat([]byte(strings.Repeat("A", 76)+"\r\n"), 46_000)...)
	return large, protections(sealed(Submission{Wire: large, Recipients: []string{"bo@example.org", "cy@example.org"}}))
}

// refusesSubmission renews every resource but submission, which the sign-in never consented to.
type refusesSubmission struct{ renewsWith }

func (r refusesSubmission) Refresh(ctx context.Context, refresh model.Secret, res accounts.Resource) (oauth.Tokens, error) {
	if res == accounts.ResourceSubmission {
		return oauth.Tokens{}, oauth.ErrInvalidGrant
	}
	return r.renewsWith.Refresh(ctx, refresh, res)
}
