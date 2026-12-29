// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/services/accounts"
)

// JMAPMethod is push through a JMAP EmailDelivery PushSubscription (RFC 8620 §7.2, RFC 8621) on
// the account's JMAP host, verified through the relay with Web Push keys (RFC 8291) made here.
type JMAPMethod struct {
	// Secrets holds the accounts' passwords.
	Secrets platform.Secrets
	// HTTP is the client the JMAP server is asked with; nil is http.DefaultClient.
	HTTP *http.Client
	// Host is where the account's JMAP server is (host[:port]); nil is its IMAP host.
	Host func(model.Account) string
}

// Kind is KindJMAP.
func (m *JMAPMethod) Kind() string { return KindJMAP }

// SetupGuide is nil: a JMAP server that offers push needs nothing set up.
func (m *JMAPMethod) SetupGuide(context.Context, model.Account) *url.URL { return nil }

// Offers is whether the account's JMAP host answers a session for its password.
func (m *JMAPMethod) Offers(ctx context.Context, a model.Account) bool {
	_, err := m.discover(ctx, a)
	return err == nil
}

// Subscribe makes a PushSubscription to the relay address, waits for the verification the server
// pushes there and sends its code back. A subscription the server made is destroyed again
// whatever went wrong after, a cancel included.
func (m *JMAPMethod) Subscribe(ctx context.Context, s Setup) (string, error) {
	keys, err := relay.GenerateKeys()
	if err != nil {
		return "", err
	}
	if err := s.KeepSecret(keys.Raw()); err != nil {
		return "", err
	}
	c, err := m.client(ctx, s.Account)
	if err != nil {
		return "", err
	}
	if s.Subscription.PushURL == nil || s.AwaitHeld == nil {
		return "", ErrJMAP
	}
	// Without ctx's cancel (the adapter bounds it): a subscription the server made must be known
	// here to be removed again.
	id, err := c.CreatePushSubscription(context.WithoutCancel(ctx), s.DeviceClientID, s.Subscription.PushURL.String(),
		keys.P256DH(), keys.AuthString(), s.Until)
	if err != nil {
		return "", viaJMAP(err)
	}
	code, err := s.AwaitHeld(ctx, func(body []byte) (string, bool) {
		plain, err := keys.Decrypt(body)
		if err != nil {
			return "", false
		}
		code := jmap.VerificationCode(plain, id)
		return code, code != ""
	})
	if err == nil {
		err = viaJMAP(c.Verify(ctx, id, code))
	}
	if err != nil {
		clean, cancel := cleanupContext(ctx)
		defer cancel()
		_ = c.Destroy(clean, id)
		return "", err
	}
	return id, nil
}

// Renew moves the subscription's expiry on: Gone when the server no longer has it, Unknown when
// it could not be asked.
func (m *JMAPMethod) Renew(ctx context.Context, handle string, a model.Account, until time.Time, _ *RelayAccess) (Renewal, error) {
	c, err := m.client(ctx, a)
	if err != nil {
		return Unknown, err
	}
	switch err := c.Renew(ctx, handle, until); {
	case err == nil:
		return Kept, nil
	case errors.Is(err, jmap.ErrNotFound):
		return Gone, nil
	default:
		return Unknown, viaJMAP(err)
	}
}

// Remove destroys the subscription.
func (m *JMAPMethod) Remove(ctx context.Context, handle string, a model.Account, _ *RelayAccess) error {
	c, err := m.client(ctx, a)
	if err != nil {
		return err
	}
	return viaJMAP(c.Destroy(ctx, handle))
}

// client is a session on the account's JMAP host, signed in with its password.
func (m *JMAPMethod) client(ctx context.Context, a model.Account) (*jmap.Client, error) {
	c, err := m.discover(ctx, a)
	switch {
	case errors.Is(err, ErrStorage):
		return nil, ErrStorage
	case errors.Is(err, errNoPassword):
		return nil, ErrJMAP
	case err != nil:
		return nil, viaJMAP(err)
	}
	return c, nil
}

// errNoPassword is an account with no password kept.
var errNoPassword = errors.New("push: no password kept")

// discover is a client of the account's JMAP host; the adapter's error as it is.
func (m *JMAPMethod) discover(ctx context.Context, a model.Account) (*jmap.Client, error) {
	if m.Secrets == nil {
		return nil, ErrStorage
	}
	password, ok, err := accounts.ReadSecret(m.Secrets, accounts.PasswordKey(a.ID), a)
	if err != nil {
		return nil, ErrStorage
	}
	if !ok || password.IsZero() {
		return nil, errNoPassword
	}
	c, _, err := jmap.Discover(ctx, m.HTTP, m.host(a), a.User, password)
	return c, err
}

func (m *JMAPMethod) host(a model.Account) string {
	if m.Host != nil {
		return m.Host(a)
	}
	return a.IMAP.Host
}

// viaJMAP is a JMAP failure as push's: the mail server not answering (unreachable, timed out,
// busy, a server error) is ErrMailServer, which trying again may mend; the password refused (401)
// is ErrSignIn, which the owner mends; anything else is it refusing, ErrJMAP.
func viaJMAP(err error) error {
	if err == nil {
		return nil
	}
	var h *jmap.HTTPError
	if errors.Is(err, jmap.ErrAuth) || errors.As(err, &h) && h.Status == http.StatusUnauthorized {
		return fmt.Errorf("%w: %v", ErrSignIn, err)
	}
	switch {
	case errors.Is(err, jmap.ErrTimeout), errors.Is(err, jmap.ErrTransport):
	case errors.As(err, &h) && (h.Status >= 500 || h.Status == 429 || h.Status == 408):
	default:
		return fmt.Errorf("%w: %v", ErrJMAP, err)
	}
	return fmt.Errorf("%w: %v", ErrMailServer, err)
}
