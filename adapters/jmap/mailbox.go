// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
)

// MARK: mailboxes

// Mailbox is a mailbox as the server lists it (RFC 8621 §2).
type Mailbox struct {
	ID, Name, ParentID, Role string
	SortOrder                int
}

// Mailboxes is every mailbox of the account and the Mailbox state.
func (c *Client) Mailboxes(ctx context.Context) ([]Mailbox, string, error) {
	responses, err := c.call(ctx, []invocation{{name: "Mailbox/get", id: "0",
		args: c.args(map[string]any{"ids": nil, "properties": []string{"id", "name", "parentId", "role", "sortOrder"}})}})
	if err != nil {
		return nil, "", err
	}
	raw, err := result(responses, "0", "Mailbox/get")
	if err != nil {
		return nil, "", err
	}
	return readMailboxes(raw)
}

// readMailboxes is Mailbox/get's list, each with an id and a name, at most maxMailboxes.
func readMailboxes(raw json.RawMessage) ([]Mailbox, string, error) {
	var r struct {
		State string            `json:"state"`
		List  []json.RawMessage `json:"list"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return nil, "", ErrMalformed
	}
	out := []Mailbox{}
	for _, item := range r.List {
		if len(out) == maxMailboxes {
			break
		}
		var m struct {
			ID        string  `json:"id"`
			Name      string  `json:"name"`
			ParentID  *string `json:"parentId"`
			Role      *string `json:"role"`
			SortOrder int     `json:"sortOrder"`
		}
		if json.Unmarshal(item, &m) != nil || !validID(m.ID) || clip(m.Name, maxString) == "" {
			continue
		}
		b := Mailbox{ID: m.ID, Name: m.Name, SortOrder: m.SortOrder}
		if m.ParentID != nil && validID(*m.ParentID) {
			b.ParentID = *m.ParentID
		}
		if m.Role != nil {
			b.Role = strings.ToLower(clip(*m.Role, 64))
		}
		out = append(out, b)
	}
	return out, clip(r.State, maxString), nil
}

// validID is an Id as RFC 8620 §1.2 has it: 1 to 255 octets of letters, digits, "-" and "_".
func validID(id string) bool {
	if id == "" || len(id) > 255 {
		return false
	}
	for i := 0; i < len(id); i++ {
		b := id[i]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_') {
			return false
		}
	}
	return true
}

// MailboxProps are a mailbox's name and parent ("" for the top), as one is made or changed.
type MailboxProps struct {
	Name, ParentID string
}

func (m MailboxProps) object() map[string]any {
	var parent any
	if m.ParentID != "" {
		parent = m.ParentID
	}
	return map[string]any{"name": m.Name, "parentId": parent}
}

// SetResult is a /set's answer: what was made (by creation id), updated and destroyed, and why
// what was not was refused (by id, the SetError's type).
type SetResult struct {
	Created                              map[string]string
	Updated, Destroyed                   []string
	NotCreated, NotUpdated, NotDestroyed map[string]string
}

// SetMailboxes makes, changes (renamed, moved) and destroys mailboxes in one Mailbox/set; a
// destroyed mailbox's Emails go only from it (onDestroyRemoveEmails: those in it alone are
// destroyed).
func (c *Client) SetMailboxes(ctx context.Context, create, update map[string]MailboxProps, destroy []string) (SetResult, error) {
	return c.setMailboxes(ctx, create, update, destroy, true)
}

// DestroyEmptyMailbox destroys a mailbox only while it holds no Email: else it is not destroyed,
// mailboxHasEmail.
func (c *Client) DestroyEmptyMailbox(ctx context.Context, id string) (SetResult, error) {
	return c.setMailboxes(ctx, nil, nil, []string{id}, false)
}

func (c *Client) setMailboxes(ctx context.Context, create, update map[string]MailboxProps, destroy []string, removeEmails bool) (SetResult, error) {
	fields := map[string]any{"onDestroyRemoveEmails": removeEmails}
	if len(create) > 0 {
		made := map[string]any{}
		for cid, m := range create {
			made[cid] = m.object()
		}
		fields["create"] = made
	}
	if len(update) > 0 {
		changed := map[string]any{}
		for id, m := range update {
			changed[id] = m.object()
		}
		fields["update"] = changed
	}
	if len(destroy) > 0 {
		fields["destroy"] = destroy
	}
	return c.setMethod(ctx, "Mailbox/set", fields)
}

func (c *Client) setMethod(ctx context.Context, name string, fields map[string]any) (SetResult, error) {
	responses, err := c.call(ctx, []invocation{{name: name, id: "0", args: c.args(fields)}})
	if err != nil {
		return SetResult{}, err
	}
	raw, err := result(responses, "0", name)
	if err != nil {
		return SetResult{}, err
	}
	return readSetResult(raw)
}

// readSetResult reads a /set's answer, at most maxListed of each.
func readSetResult(raw json.RawMessage) (SetResult, error) {
	var r struct {
		Created      map[string]json.RawMessage `json:"created"`
		Updated      map[string]json.RawMessage `json:"updated"`
		Destroyed    []string                   `json:"destroyed"`
		NotCreated   map[string]json.RawMessage `json:"notCreated"`
		NotUpdated   map[string]json.RawMessage `json:"notUpdated"`
		NotDestroyed map[string]json.RawMessage `json:"notDestroyed"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return SetResult{}, ErrMalformed
	}
	out := SetResult{Created: map[string]string{}, NotCreated: setErrors(r.NotCreated),
		NotUpdated: setErrors(r.NotUpdated), NotDestroyed: setErrors(r.NotDestroyed)}
	for cid, made := range r.Created {
		var m struct {
			ID string `json:"id"`
		}
		if len(out.Created) < maxListed && json.Unmarshal(made, &m) == nil && validID(m.ID) {
			out.Created[cid] = m.ID
		}
	}
	for id := range r.Updated {
		if len(out.Updated) < maxListed && validID(id) {
			out.Updated = append(out.Updated, id)
		}
	}
	for _, id := range r.Destroyed {
		if len(out.Destroyed) < maxListed && validID(id) {
			out.Destroyed = append(out.Destroyed, id)
		}
	}
	slices.Sort(out.Updated)
	return out, nil
}

func setErrors(m map[string]json.RawMessage) map[string]string {
	out := map[string]string{}
	for id, raw := range m {
		if len(out) == maxListed {
			break
		}
		var e struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(raw, &e)
		out[id] = clip(e.Type, 64)
	}
	return out
}
