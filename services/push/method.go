// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package push keeps the phone's push: the relay device, a relay subscription per account and
// the server side of the push method that makes the account's mail server push to it, kept alive
// by renewals and made again when the relay or the mail server lost it. Methods join through the
// Method extension point; the build's composition lists them.
package push

import (
	"context"
	"net/url"
	"time"

	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/model"
)

// KindJMAP is the kind of JMAP PushSubscription (RFC 8620 §7.2), Stalwart's push.
const KindJMAP = "jmap"

// RelayCall is a device-authenticated call to path (segments only, under the relay's base) for a
// method's own routes: the status and body whatever the status.
type RelayCall func(ctx context.Context, method, path string, body []byte) (status int, resp []byte, err error)

// RelayAccess is a method's way to the relay as the device its subscription is on.
type RelayAccess struct {
	Subscription relay.Subscription
	Call         RelayCall
}

// HeldWait polls the relay's held body until match takes it (ok true), and answers what match
// made of it; relay.ErrTimeout at the deadline.
type HeldWait func(ctx context.Context, match func(body []byte) (string, bool)) (string, error)

// Setup is what a method needs to set up the server side of one relay subscription.
type Setup struct {
	Account        model.Account
	Subscription   relay.Subscription
	DeviceClientID string
	// Until is when a server-side subscription that lapses should lapse (renewal moves it on).
	Until time.Time
	// AwaitHeld polls the relay's held body until the match takes it.
	AwaitHeld HeldWait
	// KeepSecret keeps a secret of the method's (JMAP's Web Push keys) in the secret store under
	// the subscription, removed with the registration.
	KeepSecret func(secret []byte) error
	// Relay is the relay as this subscription's device.
	Relay *RelayAccess
	// Address is, for an addressed method, the address the owner's sender posts to, which
	// Subscribe checks; nil otherwise.
	Address *Address
}

// Renewal is what renewing a server-side subscription found.
type Renewal int

const (
	// Kept: still there (moved on, or written again).
	Kept Renewal = iota
	// Gone: the mail server no longer has it; push is made again from scratch.
	Gone
	// Unknown: the mail server could not be asked; tried again on the next run.
	Unknown
)

// Method is one way of making a mail server push to the relay: the extension point push methods
// join. The build's composition lists them; the first that offers push for an account is used.
type Method interface {
	Kind() string
	// SetupGuide is where the account's server side is set up, once Subscribe found it is not;
	// nil when there is nothing to set up or no guide fits. Asks the mail server nothing.
	SetupGuide(ctx context.Context, a model.Account) *url.URL
	// Offers is whether this account's server can push this way. Any failure is false.
	Offers(ctx context.Context, a model.Account) bool
	// Subscribe makes the server push to the subscription and proves it does; it answers the
	// server-side handle. It undoes whatever it made before failing.
	Subscribe(ctx context.Context, s Setup) (handle string, err error)
	// Renew moves the server side on to until. r is the relay as the registration's device; nil
	// when the device is not registered there (renewal then works on the mail server alone). The
	// error is the cause behind Unknown (nil with Kept and Gone), for the log: it never carries a
	// URL, a token, an address or a server's own words.
	Renew(ctx context.Context, handle string, a model.Account, until time.Time, r *RelayAccess) (Renewal, error)
	// Remove removes the server side; called while the relay subscription still exists.
	Remove(ctx context.Context, handle string, a model.Account, r *RelayAccess) error
}

// Address is an address a sender of the owner's posts to, and the method's handle for it.
type Address struct {
	Handle string
	URL    *url.URL
}

// AddressedMethod is a method whose server side is a sender the owner sets up with an address
// the app shows. Never chosen automatically: the owner asks for an address first, and Subscribe
// (with Setup.Address) checks that the sender posts to it.
type AddressedMethod interface {
	Method
	// Recognizes is whether u is an address this method hands out on the relay at relayBase;
	// asked before anything is made at the relay, so text that is not one is refused at once.
	Recognizes(u *url.URL, relayBase *url.URL) bool
	// Issue makes a new address for the subscription.
	Issue(ctx context.Context, r *RelayAccess) (Address, error)
	// Join joins the subscription to an address a sender already posts to; nil when it is not one.
	Join(ctx context.Context, u *url.URL, r *RelayAccess) (*Address, error)
}

// FolderMethod is a method whose server side must be told which folders besides the Inbox wake
// the phone: the folders whose new mail alerts. A method that is not one wakes it for every
// folder already (JMAP's EmailDelivery).
type FolderMethod interface {
	Method
	// SetFolders makes the server side wake the phone for exactly folders besides the Inbox, and
	// answers the handle after it; covered is false where this server cannot.
	SetFolders(ctx context.Context, handle string, a model.Account, folders []model.Folder, r *RelayAccess) (next string, covered bool, err error)
}
