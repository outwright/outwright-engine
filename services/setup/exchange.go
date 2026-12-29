// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/platform"
)

// RetiredParts is the parts the app wrote once and no longer reads: a file that holds one is
// still read, and the part is passed over without being listed as left out. "settings" carried
// the app's own settings, which stay on each device.
var RetiredParts = map[string]bool{"settings": true}

// Exchange makes a setup from the build's parts, and brings one here: the accounts first (the
// other parts may speak of them), then the rest by name.
type Exchange struct {
	Parts *Registry
	// Device is this device's name, written into what it makes.
	Device string
	// Parameters is the Argon2 cost a new file is sealed with (a file is opened with its own);
	// the zero value is adapter.WriterParameters.
	Parameters adapter.Argon2Parameters
	// Secrets keeps what bringing a setup here remembers for the next time (Memory); nil
	// remembers nothing.
	Secrets platform.Secrets
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// SignIn signs this device in to the account with address, brought here by a direct move
	// without its sign-in, by a sign-in approved on the other device: it hands approve the page
	// for the other device's owner. ErrSignInNotNeeded when the account here has its sign-in,
	// ErrNoDeviceSignIn when its server offers no such sign-in. Nil: no such sign-in in this build.
	SignIn func(ctx context.Context, address string, approve func(Approval) error) error
}

// Approval is a sign-in for the other device's owner to approve: the page, the code to type there
// when the page does not carry it, and how long it lasts in seconds.
type Approval struct {
	URI       string
	UserCode  string
	ExpiresIn int
	// Account is the address of the account signed in to.
	Account string
}

// The endings of Exchange.SignIn other than a sign-in.
var (
	// ErrSignInNotNeeded is an account whose sign-in came with the setup.
	ErrSignInNotNeeded = errors.New("setup: the account's sign-in came with the setup")
	// ErrNoDeviceSignIn is an account whose server offers no sign-in approved on another device.
	ErrNoDeviceSignIn = errors.New("setup: the account's server offers no sign-in approved on another device")
)

// PartItems is what one part of a setup holds.
type PartItems struct {
	Name  string
	Items []Item
}

// Preview is what a setup holds, before anything is added: the items of each part this build
// reads, and the parts it does not.
type Preview struct {
	Bundle adapter.Bundle
	// Items is the parts this build reads, in the order they are restored.
	Items []PartItems
	// NotInThisBuild is the titles of the parts this build has no reader for, or a newer version
	// than it reads; "" for a part with nothing fit to show, which the owner is shown in words of
	// the client's own.
	NotInThisBuild []string
	// Unreadable is the titles of the parts this build reads whose content it could not read:
	// left out, the others restored all the same.
	Unreadable []string
	// Differences is what the setup holds that this device already has otherwise, in the order
	// the parts are restored; one the owner kept before, with neither side changed since, is not
	// here.
	Differences []Difference
	// LeftOff is the addresses, lower-cased and sorted, of the accounts it holds that the owner
	// left off this device.
	LeftOff []string
}

func (e *Exchange) parameters() adapter.Argon2Parameters {
	if e.Parameters == (adapter.Argon2Parameters{}) {
		return adapter.WriterParameters
	}
	return e.Parameters
}

// Items is what a setup made now would carry, read without a secret: shown before the owner
// unlocks.
func (e *Exchange) Items(ctx context.Context) []Item {
	var out []Item
	for _, p := range e.Parts.Parts() {
		out = append(out, p.Items(ctx)...)
	}
	return out
}

// ExportBundle is what every part holds now, unsealed, and what went into it for the owner to
// see: a file's content, or what a direct move sends.
func (e *Exchange) ExportBundle(ctx context.Context) (adapter.Bundle, []Item, error) {
	now := time.Now
	if e.Now != nil {
		now = e.Now
	}
	held := map[string]adapter.Part{}
	var items []Item
	for _, p := range e.Parts.Parts() {
		content, err := p.Export(ctx)
		if err != nil {
			return adapter.Bundle{}, nil, err
		}
		summary, err := p.Summary(content)
		if err != nil {
			return adapter.Bundle{}, nil, err
		}
		held[p.Name()] = adapter.Part{Version: p.Version(), Title: p.Title(), Content: content}
		items = append(items, summary...)
	}
	b := adapter.Bundle{Version: adapter.BundleVersion, Created: now().UTC().Truncate(time.Second), Device: e.Device, Parts: held}
	return b, items, nil
}

// Export is a setup file sealed with pass, and what went into it. Its parts are told it is for a
// file (ForFile).
func (e *Exchange) Export(ctx context.Context, pass adapter.Passphrase) ([]byte, []Item, error) {
	b, items, err := e.ExportBundle(context.WithValue(ctx, forFileKey{}, true))
	if err != nil {
		return nil, nil, err
	}
	file, err := adapter.WriteBundleWith(b, pass, e.parameters())
	if err != nil {
		return nil, nil, err
	}
	return file, items, nil
}

// Preview reads what each part of b holds, and how it differs from this device; nothing is added.
// A part whose content cannot be read is listed as such, has no differences, and never stops the
// others.
func (e *Exchange) Preview(ctx context.Context, b adapter.Bundle) Preview {
	memory := Memory{}
	if e.Secrets != nil {
		memory = LoadMemory(e.Secrets)
	}
	return e.preview(ctx, b, memory)
}

func (e *Exchange) preview(ctx context.Context, b adapter.Bundle, memory Memory) Preview {
	p := Preview{Bundle: b}
	known := map[string]bool{}
	for _, part := range e.Parts.Parts() {
		held, ok := b.Parts[part.Name()]
		if !ok || held.Version > part.Version() {
			continue
		}
		known[part.Name()] = true
		items, err := part.Summary(held.Content)
		if err != nil {
			p.Unreadable = append(p.Unreadable, part.Title())
			continue
		}
		p.Items = append(p.Items, PartItems{Name: part.Name(), Items: items})
		// Only the part's own: a part never speaks for another.
		for _, d := range part.Differences(ctx, held.Content) {
			if d.Part == part.Name() && !memory.isKept(d) {
				p.Differences = append(p.Differences, d)
			}
		}
	}
	var notRead []string
	for name := range b.Parts {
		if !known[name] && !RetiredParts[name] {
			notRead = append(notRead, name)
		}
	}
	slices.Sort(notRead)
	for _, name := range notRead {
		label, _ := b.Label(name)
		p.NotInThisBuild = append(p.NotInThisBuild, label)
	}
	accounts := p.accounts()
	for _, address := range memory.LeftOff {
		if accounts[address] {
			p.LeftOff = append(p.LeftOff, address)
		}
	}
	slices.Sort(p.LeftOff)
	p.LeftOff = slices.Compact(p.LeftOff)
	return p
}

// accounts is the addresses, lower-cased, of the accounts the preview holds.
func (p Preview) accounts() map[string]bool {
	out := map[string]bool{}
	for _, part := range p.Items {
		for _, item := range part.Items {
			if item.Kind == ItemAccount {
				out[strings.ToLower(item.Label)] = true
			}
		}
	}
	return out
}

// Restore adds what the preview holds and this device does not have, part by part, leaving off
// the accounts in leavingOff (addresses). Of what is here otherwise, only the preview's
// differences in replacing are taken from the setup; every other is kept as the device has it.
// Then it remembers the owner's answers: a difference kept is not asked again while neither side
// changes, and the accounts left off stay off.
func (e *Exchange) Restore(ctx context.Context, p Preview, replacing []Difference, leavingOff []string) Report {
	return e.restore(ctx, p, replacing, leavingOff, Choices{})
}

// Sync brings b here as the owner's own copy kept in step across devices (Choices.Sync): what it
// holds and this device does not is added, except the accounts in leavingOff (addresses), and of
// what is here otherwise only the differences in replacing are taken from it. The decisions are
// the caller's: nothing is remembered and nothing remembered is read.
func (e *Exchange) Sync(ctx context.Context, b adapter.Bundle, leavingOff []string, replacing []Difference) (Preview, Report) {
	p := e.preview(ctx, b, Memory{})
	return p, e.restore(ctx, p, replacing, leavingOff, Choices{Sync: true})
}

// MergeBundle is this device's setup with remote laid over it: each part that is a Merger and
// that remote holds at the version this build writes gains remote's items keepRemote(part's name,
// item's key) keeps; the parts this build lacks are carried from remote unchanged. Remote is
// hostile: a part of it that cannot be merged leaves this device's as it is.
func (e *Exchange) MergeBundle(ctx context.Context, remote adapter.Bundle, keepRemote func(part, item string) bool) (adapter.Bundle, error) {
	b, _, err := e.ExportBundle(ctx)
	if err != nil {
		return adapter.Bundle{}, err
	}
	known := map[string]bool{}
	for _, part := range e.Parts.Parts() {
		known[part.Name()] = true
		m, ok := part.(Merger)
		offered, held := remote.Parts[part.Name()]
		if !ok || !held || offered.Version != part.Version() {
			continue
		}
		name := part.Name()
		mine := b.Parts[name]
		merged, err := m.Merge(mine.Content, offered.Content, func(item string) bool { return keepRemote(name, item) })
		if err != nil {
			continue
		}
		mine.Content = merged
		b.Parts[name] = mine
	}
	for name, part := range remote.Parts {
		if !known[name] && !RetiredParts[name] {
			b.Parts[name] = part
		}
	}
	return b, nil
}

func (e *Exchange) restore(ctx context.Context, p Preview, replacing []Difference, leavingOff []string, mode Choices) Report {
	var r Report
	wanted := map[string]bool{}
	for _, items := range p.Items {
		wanted[items.Name] = true
	}
	chosen := map[Difference]bool{}
	for _, d := range replacing {
		if slices.Contains(p.Differences, d) {
			chosen[d] = true
		}
	}
	leaving := map[string]bool{}
	for _, address := range leavingOff {
		leaving[strings.ToLower(address)] = true
	}
	for _, part := range e.Parts.Parts() {
		held, ok := p.Bundle.Parts[part.Name()]
		if !wanted[part.Name()] || !ok {
			continue
		}
		ids := map[string]bool{}
		for d := range chosen {
			if d.Part == part.Name() {
				ids[d.ID] = true
			}
		}
		r.Merge(part.Import(ctx, held.Content, held.Version, Choices{Replacing: ids, LeavingOff: leaving, Handover: mode.Handover, Sync: mode.Sync,
			File: mode.File}))
	}
	if !mode.Sync {
		e.remember(p, chosen, leaving)
	}
	for _, title := range p.Unreadable {
		r.Merge(Unreadable(title))
	}
	for _, title := range p.NotInThisBuild {
		r.Merge(NotRead(title))
	}
	return r
}

// remember keeps the owner's answers for the next time. A difference asked and kept (not chosen)
// is remembered at its state; one taken from the other side is forgotten; one of an account left
// off was never asked and is not remembered. The accounts of this preview left off are
// remembered, its others forgotten, and those of other setups stay as they were. A memory that
// cannot be read is left as it is.
func (e *Exchange) remember(p Preview, chosen map[Difference]bool, leaving map[string]bool) {
	if e.Secrets == nil {
		return
	}
	m, ok := storedMemory(e.Secrets)
	if !ok {
		return
	}
	if m.Kept == nil {
		m.Kept = map[string]string{}
	}
	for _, d := range p.Differences {
		if leaving[strings.ToLower(d.Label)] {
			continue
		}
		if chosen[d] || d.State == "" {
			delete(m.Kept, memoryKey(d))
		} else {
			m.Kept[memoryKey(d)] = d.State
		}
	}
	accounts := p.accounts()
	var leftOff []string
	for _, address := range m.LeftOff {
		if !accounts[address] {
			leftOff = append(leftOff, address)
		}
	}
	for address := range leaving {
		if accounts[address] {
			leftOff = append(leftOff, address)
		}
	}
	m.LeftOff = leftOff
	_ = m.Save(e.Secrets)
}
