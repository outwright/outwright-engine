// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
)

// ErrCannotSay is an address source that does not apply to the account: it has no word on which
// addresses the account sends from.
var ErrCannotSay = errors.New("accounts: the server cannot say which addresses the account has")

// AddressSource is where a build learns from the server which addresses an account may send
// from, registered by the build's composition. Authoritative is the list being the server's own
// word on who may send: an address it lists needs no check (smtp.CheckSender). One that does not
// apply to the account answers ErrCannotSay.
type AddressSource interface {
	Addresses(ctx context.Context, a model.Account) (found []model.SenderAddress, authoritative bool, err error)
}

// Leaver is a source told of an account about to be removed, while it can still sign in: what it
// keeps on the account's server it may take away first, or it refuses the removal.
type Leaver interface {
	Leaving(ctx context.Context, a model.Account) error
}

// Suggested is the addresses the account's server knows and the account does not send from yet,
// from the first source that has a word on the account: no wildcard, none of its own, each once,
// at most model.MaxSenderAddresses. A source that fails gives no list; the owner types instead.
func (s *Service) Suggested(ctx context.Context, id model.AccountID) ([]model.SenderAddress, bool, error) {
	a, err := s.Store.Account(ctx, id)
	if err != nil {
		return nil, false, err
	}
	for _, src := range s.Sources {
		found, authoritative, err := src.Addresses(ctx, a)
		if errors.Is(err, ErrCannotSay) {
			continue
		}
		if err != nil {
			return []model.SenderAddress{}, false, nil
		}
		return newSenders(a, found), authoritative, nil
	}
	return []model.SenderAddress{}, false, nil
}

// newSenders is found less what the account cannot take or already sends from, in order.
func newSenders(a model.Account, found []model.SenderAddress) []model.SenderAddress {
	out := []model.SenderAddress{}
	seen := map[string]bool{}
	for _, e := range a.OwnEmails() {
		seen[e] = true
	}
	for _, f := range found {
		if len(out) == model.MaxSenderAddresses {
			break
		}
		f = model.SenderAddress{Email: strings.TrimSpace(f.Email), Name: strings.TrimSpace(f.Name)}
		key := strings.ToLower(f.Email)
		if seen[key] || strings.Contains(f.Email, "*") || model.CheckSenderAddress(f) != nil {
			continue
		}
		seen[key] = true
		out = append(out, f)
	}
	return out
}

// JMAPSource lists the identities of the account's JMAP server (RFC 8621 §6), signed in with the
// account's password; not authoritative, so each is checked like a typed one. An account without
// a password, or whose server answers no JMAP session, it cannot say for. The session a server
// answers is kept while the engine runs, and so, for noJMAPKept, is a server answering none.
type JMAPSource struct {
	Secrets platform.Secrets
	// HTTP is the client the server is asked with; nil is http.DefaultClient.
	HTTP *http.Client
	// Host is where the account's JMAP server is (host[:port]); nil is its IMAP host.
	Host func(model.Account) string

	mu       sync.Mutex
	sessions map[jmapKey]*jmap.Client
	none     map[jmapKey]time.Time
}

// jmapKey is what a kept session was signed in to: the account's server, user and password (by
// its digest, never the password itself), so a change of any of them signs in again.
type jmapKey struct {
	account    model.AccountID
	host, user string
	password   [sha256.Size]byte
}

// noJMAPKept is how long a server that answered no JMAP session is not asked again.
const noJMAPKept = time.Hour

// Addresses is the account's identities.
func (j *JMAPSource) Addresses(ctx context.Context, a model.Account) ([]model.SenderAddress, bool, error) {
	if a.Auth != model.AuthPassword || j.Secrets == nil {
		return nil, false, ErrCannotSay
	}
	password, ok, err := ReadSecret(j.Secrets, PasswordKey(a.ID), a)
	if err != nil || !ok || password.IsZero() {
		return nil, false, ErrCannotSay
	}
	host := a.IMAP.Host
	if j.Host != nil {
		host = j.Host(a)
	}
	key := jmapKey{account: a.ID, host: host, user: a.User, password: sha256.Sum256([]byte(password.Reveal()))}
	c, err := j.session(ctx, key, password)
	if err != nil {
		return nil, false, ErrCannotSay
	}
	ids, err := c.Identities(ctx)
	if err != nil {
		// The session is asked again next time: it may have ended.
		j.mu.Lock()
		delete(j.sessions, key)
		j.mu.Unlock()
	}
	if errors.Is(err, jmap.ErrNotFound) {
		return nil, false, ErrCannotSay
	}
	if err != nil {
		return nil, false, err
	}
	out := make([]model.SenderAddress, 0, len(ids))
	for _, i := range ids {
		out = append(out, model.SenderAddress{Email: i.Email, Name: i.Name})
	}
	return out, false, nil
}

// session is the JMAP session the key's server answers: the one kept, else discovered and kept.
// A server that answered that it has none (noJMAP) is not asked again for noJMAPKept; one that
// could not be reached, failed for now or refused the sign-in is asked again next time.
func (j *JMAPSource) session(ctx context.Context, key jmapKey, password model.Secret) (*jmap.Client, error) {
	j.mu.Lock()
	if c, ok := j.sessions[key]; ok && !c.Stale() {
		j.mu.Unlock()
		return c, nil
	}
	if at, ok := j.none[key]; ok && time.Since(at) < noJMAPKept {
		j.mu.Unlock()
		return nil, ErrCannotSay
	}
	j.mu.Unlock()
	c, _, err := jmap.Discover(ctx, j.HTTP, key.host, key.user, password)
	j.mu.Lock()
	defer j.mu.Unlock()
	if err != nil {
		if noJMAP(err) && ctx.Err() == nil {
			if j.none == nil {
				j.none = map[jmapKey]time.Time{}
			}
			j.none[key] = time.Now()
		}
		return nil, err
	}
	if j.sessions == nil {
		j.sessions = map[jmapKey]*jmap.Client{}
	}
	j.sessions[key] = c
	delete(j.none, key)
	return c, nil
}

// noJMAP is whether a discovery's failure is the server's definite answer that it has no JMAP: it
// has no session document (a 4xx other than a refused sign-in, a timeout or too many requests), or
// answers one that is not a JMAP session. Unreachable, timed out, cancelled, a refused sign-in or
// a failure of the server's (5xx) says nothing of it.
func noJMAP(err error) bool {
	var status *jmap.HTTPError
	if errors.As(err, &status) {
		return status.Status >= 400 && status.Status < 500 && status.Status != http.StatusRequestTimeout &&
			status.Status != http.StatusTooManyRequests
	}
	return errors.Is(err, jmap.ErrMalformed)
}

// Forget lets go of what is kept of the account's server: its sessions and its answer of none.
func (j *JMAPSource) Forget(account model.AccountID) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for key := range j.sessions {
		if key.account == account {
			delete(j.sessions, key)
		}
	}
	for key := range j.none {
		if key.account == account {
			delete(j.none, key)
		}
	}
}
