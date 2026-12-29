// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/lineconn"
)

// Server entries of IMAP METADATA (RFC 5464): the annotations of the mailbox "", and the server's
// identity (IMAP ID, RFC 2971).

const (
	// maxMetadataEntries is the most entries one answer is read for.
	maxMetadataEntries = 10_000
	// maxIDFields is the most ID fields kept.
	maxIDFields = 30
)

// OffersServerMetadata is whether the server takes server entries: METADATA (server and mailbox
// entries) or METADATA-SERVER (server entries only).
func (c *Client) OffersServerMetadata() bool {
	return c.has("METADATA") || c.has("METADATA-SERVER")
}

// ServerMetadata is the named server entries the server has; one without a value is left out.
func (c *Client) ServerMetadata(ctx context.Context, names []string) (map[string]string, error) {
	if len(names) == 0 {
		return map[string]string{}, nil
	}
	var entries map[string]string
	err := c.perform(ctx, func() error {
		if !c.OffersServerMetadata() {
			return &Error{Kind: KindExtensionMissing}
		}
		list := make([]string, 0, len(names))
		for _, n := range names {
			t, err := metadataText(n)
			if err != nil {
				return err
			}
			list = append(list, t)
		}
		done, err := c.run(word("GETMETADATA"), str(""), word("("+strings.Join(list, " ")+")"))
		if err != nil {
			return err
		}
		entries = metadataEntries(done.untagged)
		return nil
	})
	return entries, err
}

// MetadataEntries is every server entry under prefix, at any depth. An entry the server answers
// that is not prefix or under it is left out: what was asked is all a caller is given.
func (c *Client) MetadataEntries(ctx context.Context, prefix string) (map[string]string, error) {
	var entries map[string]string
	err := c.perform(ctx, func() error {
		if !c.OffersServerMetadata() {
			return &Error{Kind: KindExtensionMissing}
		}
		done, err := c.run(word("GETMETADATA"), word("(DEPTH infinity)"), str(""), str(prefix))
		if err != nil {
			return err
		}
		entries = metadataEntries(done.untagged)
		maps.DeleteFunc(entries, func(name, _ string) bool { return !underEntry(name, prefix) })
		return nil
	})
	return entries, err
}

// SetServerMetadata sets server entries; a nil value removes the entry. Names and values are
// 7-bit text (all this app writes); anything else is refused (KindNo) before it is sent.
func (c *Client) SetServerMetadata(ctx context.Context, entries map[string]*string) error {
	if len(entries) == 0 {
		return nil
	}
	return c.perform(ctx, func() error {
		if !c.OffersServerMetadata() {
			return &Error{Kind: KindExtensionMissing}
		}
		var list []string
		for _, name := range slices.Sorted(maps.Keys(entries)) {
			n, err := metadataText(name)
			if err != nil {
				return err
			}
			list = append(list, n)
			if v := entries[name]; v != nil {
				t, err := metadataText(*v)
				if err != nil {
					return err
				}
				list = append(list, t)
			} else {
				list = append(list, "NIL")
			}
		}
		_, err := c.run(word("SETMETADATA"), str(""), word("("+strings.Join(list, " ")+")"))
		return err
	})
}

// underEntry is whether name is the entry prefix or one below it; entry names are compared
// without case (RFC 5464).
func underEntry(name, prefix string) bool {
	name, prefix = strings.ToLower(name), strings.TrimSuffix(strings.ToLower(prefix), "/")
	return name == prefix || strings.HasPrefix(name, prefix+"/")
}

// metadataText is a quoted 7-bit string for a METADATA list.
func metadataText(s string) (string, error) {
	clean := lineconn.Clean(s)
	if !isASCII(clean) {
		return "", &Error{Kind: KindNo, Text: "METADATA text must be 7-bit"}
	}
	return quoted(clean), nil
}

// metadataEntries is the server entries (mailbox "") of METADATA responses with a text value;
// NIL, lists and other mailboxes' entries are left out.
func metadataEntries(responses []response) map[string]string {
	entries := map[string]string{}
	for _, r := range responses {
		if r.kind != respData || r.hasNumber || r.keyword != "METADATA" || len(r.values) != 2 {
			continue
		}
		if mailbox, ok := r.values[0].text(); !ok || mailbox != "" || r.values[1].kind != kindList {
			continue
		}
		pairs := r.values[1].list
		for i := 0; i+1 < len(pairs) && len(entries) < maxMetadataEntries; i += 2 {
			name, okName := pairs[i].text()
			v, okValue := pairs[i+1].text()
			if okName && okValue {
				entries[name] = v
			}
		}
	}
	return entries
}

// ServerID is the fields the server names itself with (name, version, …); empty when it does not
// offer ID or names nothing. It sends ID NIL: the app tells the server nothing about itself.
func (c *Client) ServerID(ctx context.Context) (map[string]string, error) {
	fields := map[string]string{}
	if !c.has("ID") {
		return fields, nil
	}
	err := c.perform(ctx, func() error {
		done, err := c.run(word("ID"), word("NIL"))
		if err != nil {
			return err
		}
		fields = idFields(done.untagged)
		return nil
	})
	return fields, err
}

// idFields is the fields of an ID response with a text value; ID NIL, NIL values and anything
// else are left out. Field names are lowercased (RFC 2971's are case-insensitive).
func idFields(responses []response) map[string]string {
	fields := map[string]string{}
	for _, r := range responses {
		if r.kind != respData || r.hasNumber || r.keyword != "ID" || len(r.values) != 1 || r.values[0].kind != kindList {
			continue
		}
		pairs := r.values[0].list
		for i := 0; i+1 < len(pairs) && len(fields) < maxIDFields; i += 2 {
			name, okName := pairs[i].text()
			v, okValue := pairs[i+1].text()
			if okName && okValue {
				fields[strings.ToLower(name)] = v
			}
		}
	}
	return fields
}

// UIDsDeletedWithSubject is the UIDs in the selected folder marked \Deleted whose subject
// contains subject.
func (c *Client) UIDsDeletedWithSubject(ctx context.Context, subject string) ([]uint32, error) {
	var uids []uint32
	err := c.perform(ctx, func() error {
		var err error
		uids, err = c.search(word("DELETED"), word("SUBJECT"), str(subject))
		return err
	})
	return uids, err
}
