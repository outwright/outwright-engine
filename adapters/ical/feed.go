// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
)

// FeedObject is one calendar object cut from a published calendar: an event's master and
// overrides (one UID) with the time zones they name, as a CalDAV resource would hold them.
type FeedObject struct {
	// Href is uid:<UID>, or nouid:<etag> for an event without one.
	Href string
	// ETag is the lowercase hex SHA-256 of Data.
	ETag string
	Data []byte
}

// FeedSplit is a published calendar cut into calendar objects.
type FeedSplit struct {
	// Name is the file's X-WR-CALNAME; empty when it has none.
	Name string
	// Objects is sorted by href.
	Objects []FeedObject
	// Refused is the events that cannot be kept: no UID, or past one resource's caps. Their
	// Data is empty.
	Refused []FeedObject
}

// FeedNameLength is the longest name taken from a file's X-WR-CALNAME, in characters.
const FeedNameLength = 200

// ReadFeed cuts one published VCALENDAR (RFC 5545) into one calendar object per UID. Only
// VEVENTs are kept; VALARMs are dropped (a file someone else publishes does not ring the phone).
func ReadFeed(data []byte) (FeedSplit, error) { return ReadFeedWith(data, DefaultLimits()) }

// ReadFeedWith is ReadFeed within limits.
func ReadFeedWith(data []byte, limits Limits) (FeedSplit, error) {
	limits = limits.orDefaults()
	calendar, err := ReadPublishedWith(data, limits)
	if err != nil {
		return FeedSplit{}, err
	}
	zones := writtenZones(calendar, limits)
	g, err := grouped(calendar, limits)
	if err != nil {
		return FeedSplit{}, err
	}
	open, closing := frame(calendar.All("PRODID"))
	split := FeedSplit{Refused: g.refused}
	written := 0
	for _, uid := range g.order {
		events := g.groups[uid]
		named := zoneNames(events, zones)
		out := slices.Clone(open)
		parts := Component{Name: "VCALENDAR"}
		for _, id := range named {
			out = append(out, zones[id].data...)
			parts.Components = append(parts.Components, zones[id].component)
		}
		for _, event := range events {
			out = append(out, Write(event)...)
		}
		out = append(out, closing...)
		parts.Components = append(parts.Components, events...)
		written += len(out)
		if written > limits.MaxFeedOutputBytes {
			return FeedSplit{}, ErrTooLarge
		}
		item := FeedObject{Href: "uid:" + uid, ETag: digest(out), Data: out}
		if fitsOneResource(out, parts, limits) {
			split.Objects = append(split.Objects, item)
		} else {
			split.Refused = append(split.Refused, FeedObject{Href: item.Href, ETag: item.ETag})
		}
	}
	slices.SortFunc(split.Objects, func(a, b FeedObject) int { return strings.Compare(a.Href, b.Href) })
	if name, ok := calendar.First("X-WR-CALNAME"); ok {
		split.Name = name.Text()
		if runes := []rune(split.Name); len(runes) > FeedNameLength {
			split.Name = string(runes[:FeedNameLength])
		}
	}
	return split, nil
}

type writtenZone struct {
	component Component
	data      []byte
}

// writtenZones is the file's zones by TZID, each written once: every object naming it carries
// these bytes. A zone past its cap is left out.
func writtenZones(calendar Component, limits Limits) map[string]writtenZone {
	zones := map[string]writtenZone{}
	for _, zone := range calendar.Components {
		if zone.Name != "VTIMEZONE" {
			continue
		}
		id, ok := zone.First("TZID")
		if !ok {
			continue
		}
		if _, seen := zones[id.Value]; seen {
			continue
		}
		if data := Write(zone); len(data) <= limits.MaxFeedZoneBytes {
			zones[id.Value] = writtenZone{component: zone, data: data}
		}
	}
	return zones
}

type groups struct {
	order   []string
	groups  map[string][]Component
	refused []FeedObject
}

// grouped is the VEVENTs (VALARMs dropped) by UID in first-seen order, and those without a UID
// refused.
func grouped(calendar Component, limits Limits) (groups, error) {
	g := groups{groups: map[string][]Component{}}
	for _, event := range calendar.Components {
		if event.Name != "VEVENT" {
			continue
		}
		quiet := Component{Name: event.Name, Properties: event.Properties}
		for _, child := range event.Components {
			if child.Name != "VALARM" {
				quiet.Components = append(quiet.Components, child)
			}
		}
		uid := ""
		if p, ok := quiet.First("UID"); ok {
			uid = strings.TrimSpace(p.Text())
		}
		_, known := g.groups[uid]
		isNew := uid == "" || !known
		if isNew && len(g.order)+len(g.refused) >= limits.MaxFeedObjects {
			return groups{}, ErrTooLarge
		}
		if uid == "" {
			tag := digest(Write(quiet))
			g.refused = append(g.refused, FeedObject{Href: "nouid:" + tag, ETag: tag})
			continue
		}
		if isNew {
			g.order = append(g.order, uid)
		}
		g.groups[uid] = append(g.groups[uid], quiet)
	}
	return g, nil
}

// frame is the written start of every object (BEGIN:VCALENDAR, VERSION, the file's PRODID) and
// its end.
func frame(head []Property) (open, closing []byte) {
	closing = []byte("END:VCALENDAR\r\n")
	whole := Write(Component{Name: "VCALENDAR", Properties: append([]Property{NewProperty("VERSION", "2.0")}, head...)})
	return bytes.TrimSuffix(whole, closing), closing
}

// zoneNames is the zones the events' properties name, in the order first named.
func zoneNames(events []Component, zones map[string]writtenZone) []string {
	var named []string
	seen := map[string]bool{}
	for _, event := range events {
		for _, p := range event.Properties {
			id, ok := p.LookupParam("TZID")
			if _, known := zones[id]; ok && known && !seen[id] {
				seen[id] = true
				named = append(named, id)
			}
		}
	}
	return named
}

// fitsOneResource reports whether an object is within one CalDAV resource's caps as Read reads
// them: its bytes and its components. Lines, depth and properties were capped alike when the
// file was read.
func fitsOneResource(data []byte, calendar Component, limits Limits) bool {
	if len(data) > limits.MaxBytes {
		return false
	}
	components := 0
	stack := []Component{calendar}
	for len(stack) > 0 {
		next := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		components++
		if components > limits.MaxComponents {
			return false
		}
		stack = append(stack, next.Components...)
	}
	return true
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
