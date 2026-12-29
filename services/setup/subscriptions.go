// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/outwright/outwright-engine/adapters/dav"
	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/services/calendar"
)

// SubscriptionStore is where the subscriptions part keeps subscribed calendars: the store.
type SubscriptionStore interface {
	Subscriptions(ctx context.Context) ([]model.CalendarSubscription, error)
	AddSubscription(ctx context.Context, key, host, name string, color *int) (model.CalendarID, error)
}

// SubscriptionsConfig is what the subscriptions part works with.
type SubscriptionsConfig struct {
	Store SubscriptionStore
	// Secrets holds each subscription's address, under calendar.SubscriptionKey.
	Secrets platform.Secrets
	// Title is the part's name for the owner; "" is "Subscribed calendars".
	Title string
}

// SubscriptionsPart carries the subscribed calendars, each with its address (a secret: it often
// holds a token of its own). In the file a calendar's key is a UUID, as the phone keeps it; the
// daemon keeps it as 32 hex digits.
type SubscriptionsPart struct{ cfg SubscriptionsConfig }

// NewSubscriptionsPart is the subscriptions part over c.
func NewSubscriptionsPart(c SubscriptionsConfig) *SubscriptionsPart {
	if c.Title == "" {
		c.Title = "Subscribed calendars"
	}
	return &SubscriptionsPart{cfg: c}
}

// maxCalendarName is the longest calendar name kept, in octets.
const maxCalendarName = 1_024

type subscriptionsContent struct {
	Calendars *[]calendarEntry `json:"calendars"`
}

type calendarEntry struct {
	Address *string `json:"address"`
	Color   *int    `json:"color"`
	Key     *string `json:"key"`
	Name    *string `json:"name"`
}

// Name is "subscriptions".
func (p *SubscriptionsPart) Name() string { return "subscriptions" }

// Title is the part's name for the owner.
func (p *SubscriptionsPart) Title() string { return p.cfg.Title }

// Version is 1.
func (p *SubscriptionsPart) Version() int { return 1 }

// Export is every subscribed calendar with its address; one without an address is of no use
// anywhere else and is left out.
func (p *SubscriptionsPart) Export(ctx context.Context) ([]byte, error) {
	held, err := p.cfg.Store.Subscriptions(ctx)
	if err != nil {
		return nil, adapter.ErrUnavailable
	}
	entries := []calendarEntry{}
	for _, s := range held {
		address, ok, err := p.cfg.Secrets.Get(calendar.SubscriptionKey(s.Key))
		if err != nil {
			return nil, adapter.ErrUnavailable
		}
		key, keyed := fileKey(s.Key)
		if !ok || address.IsZero() || !keyed {
			continue
		}
		entries = append(entries, calendarEntry{Address: Ptr(address.Reveal()), Color: Ptr(s.Calendar.Color),
			Key: &key, Name: Ptr(s.Calendar.Name)})
	}
	return EncodeJSON(subscriptionsContent{Calendars: &entries})
}

// Summary is the calendars the content holds.
func (p *SubscriptionsPart) Summary(content []byte) ([]Item, error) {
	entries, _, err := readCalendars(content)
	if err != nil {
		return nil, err
	}
	out := make([]Item, 0, len(entries))
	for _, e := range entries {
		out = append(out, calendarItemOf(*e.Name))
	}
	return out, nil
}

// Items is every subscribed calendar; one whose address is missing from the secret store is left
// out of the file, which only the secret store can tell.
func (p *SubscriptionsPart) Items(ctx context.Context) []Item {
	held, _ := p.cfg.Store.Subscriptions(ctx)
	out := []Item{}
	for _, s := range held {
		out = append(out, calendarItemOf(s.Calendar.Name))
	}
	return out
}

// Differences is none: a calendar here keeps its name, colour and address.
func (p *SubscriptionsPart) Differences(context.Context, []byte) []Difference { return nil }

// Import adds the calendars this device does not have (by key or by address), and fills in the
// address of one here without it. A calendar whose key choices leave off (as the daemon keeps it,
// lower-cased) is left off.
func (p *SubscriptionsPart) Import(ctx context.Context, content []byte, version int, choices Choices) Report {
	if version > p.Version() {
		return NotRead(p.cfg.Title)
	}
	entries, skipped, err := readCalendars(content)
	if err != nil {
		return Unreadable(p.cfg.Title)
	}
	held, err := p.cfg.Store.Subscriptions(ctx)
	if err != nil {
		return Unreadable(p.cfg.Title)
	}
	// The keys here as compared, to each as kept.
	keys := map[string]string{}
	addresses := map[string]bool{}
	for _, s := range held {
		keys[storedKey(s.Key)] = s.Key
		if v, ok, err := p.cfg.Secrets.Get(calendar.SubscriptionKey(s.Key)); err == nil && ok {
			addresses[v.Reveal()] = true
		}
	}
	r := Report{Skipped: skipped}
	for _, e := range entries {
		item := calendarItemOf(*e.Name)
		u, ok := dav.FeedAddress(*e.Address)
		if len(*e.Address) > MaxSecretLength || len(*e.Name) > maxCalendarName || !ok || u.Hostname() == "" {
			r.Skipped = append(r.Skipped, Skip{Item: item, Reason: Failed})
			continue
		}
		address := u.String()
		key := storedKey(*e.Key)
		if choices.LeavesOff(key) {
			r.Skipped = append(r.Skipped, Skip{Item: item, Reason: LeftOff})
			continue
		}
		if addresses[address] {
			r.Skipped = append(r.Skipped, Skip{Item: item, Reason: AlreadyHere})
			continue
		}
		if kept, ok := keys[key]; ok {
			if p.fillAddress(address, kept, item, &r) {
				addresses[address] = true
			}
			continue
		}
		if p.cfg.Secrets.Set(calendar.SubscriptionKey(key), model.NewSecret(address)) != nil {
			r.Skipped = append(r.Skipped, Skip{Item: item, Reason: Failed})
			continue
		}
		if _, err := p.cfg.Store.AddSubscription(ctx, key, u.Hostname(), *e.Name, e.Color); err != nil {
			_ = p.cfg.Secrets.Remove(calendar.SubscriptionKey(key))
			r.Skipped = append(r.Skipped, Skip{Item: item, Reason: Failed})
			continue
		}
		keys[key] = key
		addresses[address] = true
		r.Added = append(r.Added, item)
	}
	return r
}

// fillAddress fills in the address of a calendar here without one (the secret store stayed with
// the device a backup came from); its name and colour stay. True when filled in.
func (p *SubscriptionsPart) fillAddress(address, key string, item Item, r *Report) bool {
	// It has one, or whether it has one is not known: it is left as it is.
	if v, ok, err := p.cfg.Secrets.Get(calendar.SubscriptionKey(key)); err != nil || (ok && !v.IsZero()) {
		r.Skipped = append(r.Skipped, Skip{Item: item, Reason: AlreadyHere})
		return false
	}
	if p.cfg.Secrets.Set(calendar.SubscriptionKey(key), model.NewSecret(address)) != nil {
		r.Skipped = append(r.Skipped, Skip{Item: item, Reason: Failed})
		return false
	}
	r.Restored = append(r.Restored, item)
	return true
}

func calendarItemOf(name string) Item { return Item{Kind: ItemCalendar, Label: name} }

// readCalendars is the entries of a subscriptions part, and the calendars in it that cannot be
// read (a field missing or of the wrong type, a key that is not a UUID), each skipped by its name
// where it has one as text; adapter.ErrMalformed for a part that is no list of calendars,
// adapter.ErrTooLarge over the limits.
func readCalendars(content []byte) ([]calendarEntry, []Skip, error) {
	var doc struct {
		Calendars *[]json.RawMessage `json:"calendars"`
	}
	if err := DecodeJSON(content, &doc); err != nil {
		return nil, nil, err
	}
	if doc.Calendars == nil {
		return nil, nil, adapter.ErrMalformed
	}
	if len(*doc.Calendars) > MaxItems {
		return nil, nil, adapter.ErrTooLarge
	}
	var out []calendarEntry
	var skipped []Skip
	for i, raw := range *doc.Calendars {
		var e calendarEntry
		if json.Unmarshal(raw, &e) != nil || e.Address == nil || e.Color == nil || e.Key == nil || e.Name == nil {
			skipped = append(skipped, Skip{Item: calendarItemOf(skipLabel(nameOf(raw), i+1)), Reason: Failed})
			continue
		}
		if _, ok := uuidText(*e.Key); !ok {
			skipped = append(skipped, Skip{Item: calendarItemOf(skipLabel(*e.Name, i+1)), Reason: Failed})
			continue
		}
		out = append(out, e)
	}
	return out, skipped, nil
}

// nameOf is the name a calendar entry gives, as text, or "" when it gives none.
func nameOf(raw json.RawMessage) string {
	var named struct {
		Name json.RawMessage `json:"name"`
	}
	var name string
	if json.Unmarshal(raw, &named) != nil || json.Unmarshal(named.Name, &name) != nil {
		return ""
	}
	return name
}

// storedKey is a key as the daemon keeps it: a UUID's 32 hex digits in lower case; any other key
// as it is.
func storedKey(key string) string {
	if _, ok := uuidText(key); ok {
		return strings.ToLower(strings.ReplaceAll(key, "-", ""))
	}
	return key
}

// fileKey is a key as the file carries it: a UUID in capitals, as the phone writes one; false for
// a key that is none.
func fileKey(key string) (string, bool) {
	if len(key) == 32 {
		key = key[0:8] + "-" + key[8:12] + "-" + key[12:16] + "-" + key[16:20] + "-" + key[20:32]
	}
	text, ok := uuidText(key)
	return strings.ToUpper(text), ok
}

// Merge is local with the calendars of remote that keepRemote names (by key, as the daemon keeps
// it: 32 hex digits in lower case) and local lacks, each entry as remote has it. Both contents are
// hostile; an entry of remote without a UUID for its key is left out.
func (p *SubscriptionsPart) Merge(local, remote []byte, keepRemote func(item string) bool) ([]byte, error) {
	return mergeList(local, remote, "calendars", func(raw json.RawMessage) (string, bool) {
		var keyed struct {
			Key *string `json:"key"`
		}
		if json.Unmarshal(raw, &keyed) != nil || keyed.Key == nil {
			return "", false
		}
		if _, ok := uuidText(*keyed.Key); !ok {
			return "", false
		}
		return storedKey(*keyed.Key), true
	}, keepRemote)
}
