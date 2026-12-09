// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	adapter "github.com/outwright/outwright-engine/adapters/setup"
)

// Part is one piece of the owner's setup a setup file carries (accounts, subscribed calendars,
// keys), under a name of its own and as its own versioned JSON (SETUP_FILE.md). A build registers
// its parts; the exchange walks them and never names one.
type Part interface {
	// Name is the part's name in the file, stable across versions.
	Name() string
	// Title is the part's name for the owner, written into the file beside its version, so a build
	// without the part can still say what it leaves out.
	Title() string
	// Version is the version of the JSON the part writes, and the newest it reads.
	Version() int
	// Export is the part's JSON from what this device holds; adapter.ErrUnavailable when the
	// secret store refuses.
	Export(ctx context.Context) ([]byte, error)
	// Summary is what a part's JSON holds, for the owner to see. The content is hostile.
	Summary(content []byte) ([]Item, error)
	// Items is what Export would carry, read without a secret, so it can be shown before the
	// owner unlocks.
	Items(ctx context.Context) []Item
	// Differences is what the content holds that this device already has otherwise (a password, a
	// current key), for the owner to choose between: each names what it is about, never a secret.
	// The content is hostile; what cannot be read gives none.
	Differences(ctx context.Context, content []byte) []Difference
	// Import adds what the content holds and this device does not have. Of what is here otherwise,
	// only the differences choices.Replacing names (by id) are taken from the content, and nothing
	// of an account in choices.LeavingOff is added. The content is hostile; an item that cannot be
	// added is reported, never a panic, and nothing of it is kept.
	Import(ctx context.Context, content []byte, version int, choices Choices) Report
}

// Choices is the owner's answers for one part on an import: the differences (by id) to take from
// the file, and the accounts (by address, lower-cased) to leave off this device.
type Choices struct {
	Replacing  map[string]bool
	LeavingOff map[string]bool
	// Handover is the phone's move onto its new engine: the file is this device's own, so what
	// the owner accepted on it (an organisation's root) comes as accepted.
	Handover bool
}

// Replaces is whether the owner chose the file's for the difference id.
func (c Choices) Replaces(id string) bool { return c.Replacing[id] }

// LeavesOff is whether the owner left the account with address off this device.
func (c Choices) LeavesOff(address string) bool { return c.LeavingOff[strings.ToLower(address)] }

func setOf(values ...string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, v := range values {
		out[v] = true
	}
	return out
}

// DifferenceKind is what a difference is about.
type DifferenceKind string

// The kinds of difference.
const (
	// DifferenceAccountSecret is an account's password or refresh token: its label is the address.
	DifferenceAccountSecret DifferenceKind = "accountSecret"
	// DifferenceSignature is an account's signature, written by the owner on both devices.
	DifferenceSignature DifferenceKind = "signature"
	// DifferenceServers is an account's servers and user name.
	DifferenceServers DifferenceKind = "servers"
)

// Difference is something a setup holds that this device already has otherwise: the owner
// chooses the other side's or keeps this device's. What the owner sees carries no secret.
type Difference struct {
	Kind DifferenceKind
	// Part is the name of the part it belongs to.
	Part string
	// Label is what the owner sees: an address.
	Label string
	// ID is stable within the part, and what the part is handed back when the owner takes the
	// other side's.
	ID string
	// Here and There summarise this device's side and the other's for the question (servers, a
	// signature, a key's fingerprint); "" for a side never shown, as a password. Never a secret.
	Here, There string
	// State is both sides as they are now, digested (DifferenceState): the same while neither side
	// changes, so a kept answer is remembered by it; "" for one never remembered. Never shown,
	// logged or kept outside the secret store: for a password it is derived from secrets.
	State string
}

// DifferenceState is the state of a difference between here and there: SHA-256, in hex, of both
// joined by NUL.
func DifferenceState(here, there string) string {
	sum := sha256.Sum256([]byte(here + "\x00" + there))
	return hex.EncodeToString(sum[:])
}

// ItemKind is what an item is.
type ItemKind string

// The kinds of item.
const (
	ItemAccount    ItemKind = "account"
	ItemCalendar   ItemKind = "calendar"
	ItemOwnKey     ItemKind = "ownKey"
	ItemContactKey ItemKind = "contactKey"
	// ItemAddressSettings is the settings of one address (OpenPGP's switch and defaults): its
	// label is the address.
	ItemAddressSettings ItemKind = "addressSettings"
	// ItemPart is a whole part this build cannot read: its label is the part's title.
	ItemPart ItemKind = "part"
)

// Item is one thing a setup holds, as the owner sees it.
type Item struct {
	Kind  ItemKind `json:"kind"`
	Label string   `json:"label"`
}

// SkipReason is why an item was not added.
type SkipReason string

// The reasons.
const (
	// AlreadyHere is an item the device already has (the same address, the same calendar).
	AlreadyHere SkipReason = "alreadyHere"
	// NotInThisBuild is an item whose provider or part this build does not carry, or a part newer
	// than it reads.
	NotInThisBuild SkipReason = "notInThisBuild"
	// Failed is an item whose adding failed; nothing of it was kept.
	Failed SkipReason = "failed"
	// LeftOff is an account the owner left off this device.
	LeftOff SkipReason = "leftOff"
)

// Skip is an item that was not added, and why.
type Skip struct {
	Item   Item       `json:"item"`
	Reason SkipReason `json:"reason"`
}

// Report is what an import did.
type Report struct {
	Added   []Item `json:"added,omitempty"`
	Skipped []Skip `json:"skipped,omitempty"`
	// SignInAgain is added, but its password or token could not come along.
	SignInAgain []Item `json:"signInAgain,omitempty"`
	// NotificationsOff is added, but its Notifications switch was on and could not be set.
	NotificationsOff []Item `json:"notificationsOff,omitempty"`
	// Restored is already here without its secret (a password, a token, an address), as after a
	// backup restored without its secret store: the secret was filled in, nothing else changed.
	Restored []Item `json:"restored,omitempty"`
	// PhoneContactsOff is added with saving its contacts to the phone on, which the owner did not
	// allow: turned off. A phone's; the daemon reports none.
	PhoneContactsOff []Item `json:"phoneContactsOff,omitempty"`
	// SavesContactsToPhone is added with saving its contacts to the phone on: the phone asks for
	// access to its Contacts, and refused, turns it off and reports it in PhoneContactsOff.
	SavesContactsToPhone []Item `json:"savesContactsToPhone,omitempty"`
	// Replaced is already here otherwise, and the other side's was taken: an account's secret,
	// servers or signature the owner chose, or the owner's key in use, which comes as the other
	// side has it.
	Replaced []Item `json:"replaced,omitempty"`
	// KeptHere is on this device and not on the other side (an own key the other device does not
	// have): kept, and no longer in use.
	KeptHere []Item `json:"keptHere,omitempty"`
}

// NotRead is the report of a whole part this build does not read, by its title.
func NotRead(title string) Report {
	return Report{Skipped: []Skip{{Item: Item{Kind: ItemPart, Label: title}, Reason: NotInThisBuild}}}
}

// Unreadable is the report of a whole part whose content could not be read, by its title.
func Unreadable(title string) Report {
	return Report{Skipped: []Skip{{Item: Item{Kind: ItemPart, Label: title}, Reason: Failed}}}
}

// ChangedAnything is whether anything on the device changed: added, a secret filled in, or
// replaced from the other side.
func (r Report) ChangedAnything() bool {
	return len(r.Added) > 0 || len(r.Restored) > 0 || len(r.Replaced) > 0
}

// Merge adds o's lines to r's.
func (r *Report) Merge(o Report) {
	r.Added = append(r.Added, o.Added...)
	r.Skipped = append(r.Skipped, o.Skipped...)
	r.SignInAgain = append(r.SignInAgain, o.SignInAgain...)
	r.NotificationsOff = append(r.NotificationsOff, o.NotificationsOff...)
	r.Restored = append(r.Restored, o.Restored...)
	r.PhoneContactsOff = append(r.PhoneContactsOff, o.PhoneContactsOff...)
	r.SavesContactsToPhone = append(r.SavesContactsToPhone, o.SavesContactsToPhone...)
	r.Replaced = append(r.Replaced, o.Replaced...)
	r.KeptHere = append(r.KeptHere, o.KeptHere...)
}

// What every part shares in its JSON.
const (
	// MaxItems is the most items one part holds.
	MaxItems = 1_024
	// MaxSecretLength is the longest secret (password, token, address) a part carries, in octets.
	MaxSecretLength = 16 * 1_024
)

// EncodeJSON is v as a part's JSON: compact, a map's keys sorted, no HTML escaping.
func EncodeJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, adapter.ErrMalformed
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// DecodeJSON reads a part's JSON into v: adapter.ErrTooLarge over the part's limit,
// adapter.ErrMalformed for what does not decode.
func DecodeJSON(content []byte, v any) error {
	if len(content) > adapter.MaxPartSize {
		return adapter.ErrTooLarge
	}
	if err := json.Unmarshal(content, v); err != nil {
		return adapter.ErrMalformed
	}
	return nil
}

// Registry is a build's setup parts: the open ones, and those its composition adds.
type Registry struct {
	mu    sync.RWMutex
	parts []Part
}

// Register adds p, unless a part with its name is already there.
func (r *Registry) Register(p Part) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if slices.ContainsFunc(r.parts, func(held Part) bool { return held.Name() == p.Name() }) {
		return
	}
	r.parts = append(r.parts, p)
}

// Parts is every part, in the order they are restored: the accounts first (the others may speak
// of them), then the rest by name.
func (r *Registry) Parts() []Part {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	out := slices.Clone(r.parts)
	r.mu.RUnlock()
	slices.SortStableFunc(out, func(a, b Part) int {
		ra, rb := a.Name() != AccountsPartName, b.Name() != AccountsPartName
		switch {
		case ra != rb && !ra:
			return -1
		case ra != rb:
			return 1
		}
		return strings.Compare(a.Name(), b.Name())
	})
	return out
}

// maxSkipLabel is the most octets the label of an entry skipped for its content holds.
const maxSkipLabel = 320

// skipLabel is the address or name an entry that cannot be had gives, as a person can read it: no
// control or format character, cut to maxSkipLabel octets at a character; "#" and its place in
// the part (from 1) when nothing is left of it. The entry is hostile.
func skipLabel(text string, place int) string {
	var b strings.Builder
	for _, r := range text {
		if r == utf8.RuneError || unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > maxSkipLabel {
			break
		}
		b.WriteRune(r)
	}
	if label := strings.TrimSpace(b.String()); label != "" {
		return label
	}
	return "#" + strconv.Itoa(place)
}
