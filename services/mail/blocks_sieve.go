// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/managesieve"
	"github.com/outwright/outwright-engine/adapters/sieve"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// The Sieve paths: the block is a region of the account's active script (sieve.Apply), or of a
// script of Outwright's own when none is active. Both read the script right before writing it.

// sieveTarget is where the account's blocked mail goes in a Sieve rule: its Junk folder by name,
// and by \Junk too where the server takes special-use. Sieve names a folder in UTF-8 (RFC 5228
// § 2.7.2): the path held is IMAP's modified UTF-7 (a JMAP folder's too: its Mailbox names so
// written, joined by "/", the delimiter Stalwart names a nested mailbox with), decoded.
func (b *Blocks) sieveTarget(ctx context.Context, a model.Account, extensions []string) sieve.Target {
	t := sieve.Target{Junk: "Junk"}
	if f, ok := b.junkFolder(ctx, a.ID); ok && f.Path != "" {
		t.Junk = f.Path
		if name, ok := imap.DecodeUTF7(f.Path); ok {
			t.Junk = name
		}
	}
	t.SpecialUse = slices.ContainsFunc(extensions, func(e string) bool { return strings.EqualFold(e, "special-use") })
	return t
}

// manageSieve is the list in the account's script over ManageSieve (RFC 5804).
type manageSieve struct {
	c      *managesieve.Client
	target sieve.Target
	// sieveExts are the server's Sieve extensions.
	sieveExts []string
	// active is the active script's name ("" for none) and content, as read last.
	active, content string
}

// openManageSieve signs in to ManageSieve on the account's IMAP host with STARTTLS: errNoSieve
// when the host refuses the connection, offers no STARTTLS, takes no fileinto or refuses the
// sign-in.
func (b *Blocks) openManageSieve(ctx context.Context, a model.Account) (blockServer, error) {
	m, err := b.openManageSieveFor(ctx, a, "fileinto")
	if err != nil {
		// No typed nil in the interface.
		return nil, err
	}
	return m, nil
}

// openManageSieveFor is openManageSieve for a server that takes the Sieve extension need. A host
// found without ManageSieve (refused, no STARTTLS) is not asked again for noSieveFor, by either
// feature; a refused sign-in is errSieveSignIn.
func (b *Blocks) openManageSieveFor(ctx context.Context, a model.Account, need string) (*manageSieve, error) {
	if b.knownNoSieve(a.ID) {
		return nil, errNoSieve
	}
	m, err := b.dialManageSieve(ctx, a, need)
	if errors.Is(err, errNoManageSieve) {
		b.noteNoSieve(a.ID)
	}
	return m, err
}

// errNoManageSieve is a host with no ManageSieve: none listening, or no STARTTLS.
var errNoManageSieve = errors.Join(errNoSieve, errors.New("mail: no ManageSieve on the host"))

// errSieveSignIn is ManageSieve refusing the account's sign-in: no Sieve for the blocked senders
// (they move on sync), but no answer about the host, which is not kept.
var errSieveSignIn = errors.Join(errNoSieve, errors.New("mail: ManageSieve refused the sign-in"))

func (b *Blocks) dialManageSieve(ctx context.Context, a model.Account, need string) (*manageSieve, error) {
	port := uint16(ManageSievePort)
	if b.SievePort != nil {
		port = b.SievePort(a)
	}
	if a.IMAP.Host == "" || port == 0 {
		return nil, errNoSieve
	}
	cred, err := b.accounts.Credentials(ctx, a)
	if err != nil {
		return nil, credentialErr(err)
	}
	e := lineconn.Endpoint{Host: a.IMAP.Host, Port: port, Security: lineconn.StartTLS}
	c, err := managesieve.Connect(ctx, e, b.accounts.TLS)
	if b.connected != nil {
		b.connected(ctx)
	}
	switch {
	case connRefused(err), errors.Is(err, managesieve.ErrNoStartTLS):
		return nil, errNoManageSieve
	case errors.Is(err, lineconn.ErrTimeout), errors.Is(err, context.DeadlineExceeded),
		err != nil && errors.Is(context.Cause(ctx), context.DeadlineExceeded):
		return nil, errors.Join(errNoAnswer, err)
	case err != nil:
		return nil, err
	}
	caps := c.Capabilities()
	if !hasExtension(caps.Sieve, need) {
		_ = c.Logout(ctx)
		return nil, errNoSieve
	}
	err = signInRenewing(ctx, b.accounts, a, cred, func(cred accounts.Credential) error {
		if cred.AccessToken.IsZero() {
			return c.AuthenticatePlain(ctx, a.User, cred.Password)
		}
		if accounts.UsesOAuthBearer(a) {
			return c.AuthenticateOAuthBearer(ctx, a.User, e.Host, e.Port, cred.AccessToken)
		}
		return c.AuthenticateXOAuth2(ctx, a.User, cred.AccessToken)
	}, func(err error) bool { return errors.Is(err, managesieve.ErrAuth) })
	if errors.Is(err, managesieve.ErrAuth) {
		_ = c.Logout(ctx)
		return nil, errSieveSignIn
	}
	if err != nil {
		_ = c.Logout(ctx)
		return nil, err
	}
	return &manageSieve{c: c, target: b.sieveTarget(ctx, a, caps.Sieve), sieveExts: caps.Sieve}, nil
}

// hasExtension is whether a server's Sieve extensions hold name.
func hasExtension(exts []string, name string) bool {
	return slices.ContainsFunc(exts, func(e string) bool { return strings.EqualFold(e, name) })
}

func (m *manageSieve) read(ctx context.Context) ([]string, error) {
	content, err := m.readScript(ctx)
	if err != nil {
		return nil, err
	}
	return sieve.Blocked(content), nil
}

// readScript reads the active script ("" for none) and keeps it, with its name, as read last.
func (m *manageSieve) readScript(ctx context.Context) (string, error) {
	scripts, err := m.c.ListScripts(ctx)
	if err != nil {
		return "", err
	}
	m.active, m.content = "", ""
	for _, s := range scripts {
		if s.Active {
			m.active = s.Name
		}
	}
	if m.active == "" {
		return "", nil
	}
	if m.content, err = m.c.GetScript(ctx, m.active); err != nil {
		return "", err
	}
	return m.content, nil
}

func (m *manageSieve) extensions() []string { return m.sieveExts }

func (m *manageSieve) write(ctx context.Context, addrs []string) error {
	return m.writeScript(ctx, sieve.Apply(m.content, addrs, m.target))
}

// writeScript makes content the active script, against what readScript last found: into the
// active script, or Outwright's own made and activated when none is; Outwright's own script left
// empty is taken away. errScriptRefused when the server refuses it, errStale when it changed.
func (m *manageSieve) writeScript(ctx context.Context, content string) error {
	empty := strings.TrimSpace(content) == ""
	switch {
	case m.active == "" && empty:
		return nil
	case m.active == sieveScriptName && empty:
		// Outwright's own script, with nothing left in it: taken away.
		if err := m.unchanged(ctx); err != nil {
			return err
		}
		if err := m.c.SetActive(ctx, ""); err != nil {
			return err
		}
		return m.c.DeleteScript(ctx, sieveScriptName)
	}
	name := m.active
	if name == "" {
		name = sieveScriptName
	}
	if err := m.c.CheckScript(ctx, content); err != nil {
		return refusedScript(err)
	}
	if err := m.unchanged(ctx); err != nil {
		return err
	}
	if err := m.c.PutScript(ctx, name, content); err != nil {
		return refusedScript(err)
	}
	if m.active == "" {
		return m.c.SetActive(ctx, name)
	}
	return nil
}

// unchanged reads the active script again right before a write: errStale when another client
// changed it since read (ManageSieve has no conditional write, RFC 5804), so it is merged again.
func (m *manageSieve) unchanged(ctx context.Context) error {
	scripts, err := m.c.ListScripts(ctx)
	if err != nil {
		return err
	}
	active := ""
	for _, s := range scripts {
		if s.Active {
			active = s.Name
		}
	}
	if active != m.active {
		return errStale
	}
	if active == "" {
		return nil
	}
	content, err := m.c.GetScript(ctx, active)
	if err != nil {
		return err
	}
	if content != m.content {
		return errStale
	}
	return nil
}

func (m *manageSieve) regionMayVanish() bool { return true }

func (m *manageSieve) close() {
	ctx, cancel := context.WithTimeout(context.Background(), logoutWait)
	defer cancel()
	_ = m.c.Logout(ctx)
}

// refusedScript is errScriptRefused for a script the server refused for what it holds (a NO
// without a code, or one that says so), the error itself otherwise.
func refusedScript(err error) error {
	var r *managesieve.Refused
	if errors.As(err, &r) && r.Code != "TRYLATER" {
		return errors.Join(errScriptRefused, err)
	}
	return err
}

// jmapSieve is the list in the account's script over JMAP (RFC 9661).
type jmapSieve struct {
	c      *jmap.Client
	target sieve.Target
	// state, active and content are as read last; own is a script named Outwright's, inactive.
	state   string
	active  *jmap.SieveScript
	own     *jmap.SieveScript
	content string
	exts    []string
}

// openJMAP is the account's JMAP session's Sieve: errNoSieve when it offers none.
func (b *Blocks) openJMAP(ctx context.Context, a model.Account) (blockServer, error) {
	c, err := b.accounts.JMAP(ctx, a)
	if err != nil {
		if errors.Is(err, jmap.ErrAuth) {
			b.accounts.JMAPRefused(a)
		}
		return nil, jmapErr(err)
	}
	s := c.Session()
	if !s.HasSieve() {
		return nil, errNoSieve
	}
	return &jmapSieve{c: c, target: b.sieveTarget(ctx, a, s.SieveExtensions), exts: s.SieveExtensions}, nil
}

func (j *jmapSieve) read(ctx context.Context) ([]string, error) {
	content, err := j.readScript(ctx)
	if err != nil {
		return nil, err
	}
	return sieve.Blocked(content), nil
}

func (j *jmapSieve) extensions() []string { return j.exts }

// readScript reads the active script ("" for none), keeping it and the state as read last.
func (j *jmapSieve) readScript(ctx context.Context) (string, error) {
	scripts, state, err := j.c.SieveScripts(ctx)
	if err != nil {
		return "", jmapErr(err)
	}
	j.state, j.active, j.own, j.content = state, nil, nil, ""
	for i := range scripts {
		s := &scripts[i]
		switch {
		case s.IsActive:
			j.active = s
		case s.Name == sieveScriptName:
			j.own = s
		}
	}
	if j.active == nil {
		return "", nil
	}
	if j.content, err = j.c.SieveContent(ctx, j.active.BlobID); err != nil {
		return "", jmapErr(err)
	}
	return j.content, nil
}

func (j *jmapSieve) write(ctx context.Context, addrs []string) error {
	return j.writeScript(ctx, sieve.Apply(j.content, addrs, j.target))
}

// writeScript is manageSieve.writeScript over JMAP, under the state read last.
func (j *jmapSieve) writeScript(ctx context.Context, content string) error {
	var w jmap.SieveWrite
	empty := strings.TrimSpace(content) == ""
	switch {
	case j.active == nil && empty:
		return nil
	case j.active != nil && j.active.Name == sieveScriptName && empty:
		w = jmap.SieveWrite{ID: j.active.ID, Destroy: true, Deactivate: true}
	default:
		if err := j.c.ValidateSieve(ctx, content); err != nil {
			return refusedJMAP(err)
		}
		switch {
		case j.active != nil:
			w = jmap.SieveWrite{ID: j.active.ID, Content: content}
		case j.own != nil:
			w = jmap.SieveWrite{ID: j.own.ID, Content: content, Activate: true}
		default:
			w = jmap.SieveWrite{Name: sieveScriptName, Content: content, Activate: true}
		}
	}
	err := j.c.PutSieve(ctx, j.state, w)
	if errors.Is(err, jmap.ErrStateMismatch) {
		return errStale
	}
	return refusedJMAP(err)
}

func (j *jmapSieve) regionMayVanish() bool { return true }

func (j *jmapSieve) close() {}

// refusedJMAP is errScriptRefused for a script the server finds invalid, the error otherwise.
func refusedJMAP(err error) error {
	var m *jmap.MethodError
	if errors.As(err, &m) && m.Type == "invalidSieve" {
		return errors.Join(errScriptRefused, err)
	}
	if err != nil {
		return jmapErr(err)
	}
	return nil
}
