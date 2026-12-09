// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/client/names"
	"github.com/outwright/outwright-engine/protocol"
)

// own is a value the shim wrote in itself, the owner's own (an account's address in place of its
// id): never framed.
type own string

// accountBook is the owner's accounts as the shim names them: each by its address, or by its id
// when another account has the same address.
type accountBook struct {
	label map[string]string // id → how an answer names it
	id    map[string]string // an address or a name, lowercased, that names one account → its id
}

// bookOf reads accounts.list's answer.
func bookOf(list any) *accountBook {
	b := &accountBook{label: map[string]string{}, id: map[string]string{}}
	m, _ := list.(map[string]any)
	rows, _ := m["accounts"].([]any)
	type acct struct{ id, address, name string }
	var all []acct
	addresses, names := map[string]int{}, map[string]int{}
	for _, r := range rows {
		rm, _ := r.(map[string]any)
		id, _ := rm["id"].(string)
		if id == "" {
			continue
		}
		address, _ := rm["address"].(string)
		name, _ := rm["name"].(string)
		a := acct{id, strings.ToLower(strings.TrimSpace(address)), strings.ToLower(strings.TrimSpace(name))}
		all = append(all, a)
		addresses[a.address]++
		names[a.name]++
	}
	for _, a := range all {
		b.label[a.id] = a.id
		if a.address != "" && addresses[a.address] == 1 {
			b.label[a.id] = a.address
			b.id[a.address] = a.id
		}
		if a.name != "" && names[a.name] == 1 && addresses[a.name] == 0 {
			b.id[a.name] = a.id
		}
	}
	return b
}

// lookup is the id of the account a value names: its id, its address or its name.
func (b *accountBook) lookup(v string) (string, bool) {
	if b == nil {
		return "", false
	}
	if _, ok := b.label[v]; ok {
		return v, true
	}
	id, ok := b.id[strings.ToLower(strings.TrimSpace(v))]
	return id, ok
}

// book is the owner's accounts, read once a call.
func (c *Call) book(ctx context.Context) *accountBook {
	if c.known != nil {
		return c.known
	}
	c.known = &accountBook{}
	end, err := c.d.Run(ctx, protocol.CommandRequest{Command: "accounts.list"}, nil)
	if err != nil || end.Type != protocol.TypeResult {
		return c.known
	}
	var v any
	if json.Unmarshal(end.Payload, &v) == nil {
		c.known = bookOf(v)
		c.accountsRead = end.Payload
	}
	return c.known
}

// resolved are a command's params with each account named by address or name given as its id,
// and each folder, calendar and address book named by name given as its id, which the daemon
// takes; a name that matches nothing, or more than one, is the error event the daemon would answer.
func (c *Call) resolved(ctx context.Context, command string, p map[string]string) (map[string]string, *protocol.Event) {
	cmd := c.command(command)
	out := make(map[string]string, len(p))
	for k, v := range p {
		out[k] = v
	}
	for _, param := range cmd.Params {
		v, set := out[param.Name]
		if param.Of != protocol.OfAccount || !set || v == "" {
			continue
		}
		if id, ok := c.book(ctx).lookup(v); ok {
			out[param.Name] = id
		}
	}
	c.resolver()
	if c.accountsRead != nil {
		// The account list this call read already, not read again.
		c.names.Know(protocol.OfAccount, c.accountsRead)
		c.accountsRead = nil
	}
	if err := c.names.Resolve(ctx, cmd, out); err != nil {
		e := &protocol.Event{Type: protocol.TypeError, Code: protocol.CodeResolveFailed, Msg: err.Error()}
		if ne := (*names.Error)(nil); errors.As(err, &ne) {
			e.Param = ne.Param
		}
		return nil, e
	}
	return out, nil
}

// resolver is the call's name resolver, made once.
func (c *Call) resolver() *names.Resolver {
	if c.names == nil {
		c.names = &names.Resolver{Run: c.d, Available: func(name string) bool { return c.command(name).Available },
			AccountHint: "give account to say which"}
	}
	return c.names
}

// folderIn is the id of the folder a name gives in the account a name gives, or the tool error
// that says which of the two matched nothing, or more than one.
func (c *Call) folderIn(ctx context.Context, account, folder string) (string, *sdk.CallToolResult) {
	cmd := protocol.Command{Params: []protocol.Param{
		{Name: "account", Kind: protocol.KindID, Of: protocol.OfAccount},
		{Name: "folder", Kind: protocol.KindID, Of: protocol.OfFolder},
	}}
	p := map[string]string{"account": account, "folder": folder}
	err := c.resolver().Resolve(ctx, cmd, p)
	if err == nil {
		return p["folder"], nil
	}
	if id, ok := c.folderOfKind(ctx, account, folder); ok {
		return id, nil
	}
	return "", failed(err.Error())
}

// folderOfKind is the id of the account's folder of the kind a word names (inbox, sent, drafts,
// archive, trash, junk, as the search language knows them), whatever the folder is called.
func (c *Call) folderOfKind(ctx context.Context, account, word string) (string, bool) {
	kind := strings.ToLower(strings.TrimSpace(word))
	if !slices.Contains([]string{"inbox", "sent", "drafts", "archive", "trash", "junk"}, kind) {
		return "", false
	}
	acct, ok := c.book(ctx).lookup(account)
	if !ok {
		return "", false
	}
	v, _, res := c.payload(ctx, "mail.folders", nil)
	if res != nil {
		return "", false
	}
	for _, r := range rowsOf(v, "folders") {
		if r["account"] == acct && r["kind"] == kind {
			id, _ := r["id"].(string)
			return id, id != ""
		}
	}
	return "", false
}

// SettingKey is a setting's key as the daemon takes it: an account's own setting named by the
// account's address (signature.me@example.org) is named by its id.
func (c *Call) SettingKey(ctx context.Context, key string) string {
	base, rest, ok := strings.Cut(key, ".")
	if !ok {
		return key
	}
	// One of an account's addresses: openpgp.me@example.org/info@example.org.
	account, address, perAddress := strings.Cut(rest, "/")
	if id, found := c.book(ctx).lookup(account); found {
		if perAddress {
			return base + "." + id + "/" + address
		}
		return base + "." + id
	}
	return key
}

// accountKeys are the fields that name an account.
var accountKeys = map[string]bool{"account": true, "default_account": true}

// hasAccount is whether a payload names an account anywhere.
func hasAccount(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		for k, val := range v {
			if _, isString := val.(string); isString && accountKeys[k] || hasAccount(val) {
				return true
			}
		}
	case []any:
		for _, val := range v {
			if hasAccount(val) {
				return true
			}
		}
	}
	return false
}

// tidy is a payload as an agent is given it: each account named as the book names it, and what
// says nothing left out (an empty field, a no, a reply-to that is the sender, a folder's kind when
// it has none of its own, a path that is the name).
func tidy(v any, b *accountBook) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, val := range v {
			if s, isString := val.(string); isString && accountKeys[k] && b != nil {
				if label, ok := b.label[s]; ok {
					out[k] = own(label)
					continue
				}
			}
			if t := tidy(val, b); !empty(t) {
				out[k] = t
			}
		}
		if rt, ok := out["reply_to"].([]any); ok && len(rt) == 1 && reflect.DeepEqual(rt[0], out["from"]) {
			delete(out, "reply_to")
		}
		if out["folder_kind"] == "other" {
			delete(out, "folder_kind")
		}
		if p, ok := out["path"].(string); ok && p == out["name"] {
			delete(out, "path")
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, val := range v {
			out[i] = tidy(val, b)
		}
		return out
	}
	return v
}

// empty is a value that says nothing: none, no, an empty text, list or object.
func empty(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case bool:
		return !v
	case string:
		return v == ""
	case own:
		return v == ""
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	}
	return false
}

// waitsForNothing is a count of what waits that counts none: every number in it zero.
func waitsForNothing(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		for _, val := range v {
			if !waitsForNothing(val) {
				return false
			}
		}
		return true
	case []any:
		return len(v) == 0
	case float64:
		return v == 0
	}
	return empty(v)
}

// terse is an acting tool's answer without what the agent gave it: every field but the trusted,
// which are the ids and the outcome, left out where it holds text.
func terse(v any, trusted map[string]bool) any {
	switch v := v.(type) {
	case string:
		return nil
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, val := range v {
			if trusted[k] {
				out[k] = val
			} else if t := terse(val, trusted); !empty(t) {
				out[k] = t
			}
		}
		return out
	case []any:
		var out []any
		for _, val := range v {
			if t := terse(val, trusted); !empty(t) {
				out = append(out, t)
			}
		}
		return out
	}
	return v
}

// only is a payload with only the named fields, and the objects and lists they are in.
func only(v any, fields []string) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, val := range v {
			if slices.Contains(fields, k) {
				out[k] = val
			} else if t := only(val, fields); !empty(t) {
				out[k] = t
			}
		}
		return out
	case []any:
		var out []any
		for _, val := range v {
			if t := only(val, fields); !empty(t) {
				out = append(out, t)
			}
		}
		return out
	}
	return nil
}

// longLink is a link in a text; one longer than linkMax is written short.
var longLink = regexp.MustCompile(`https?://[^\s()<>\[\]"']+`)

const linkMax = 80

// shortLinks writes every long link in a text field short, as its scheme and host: the rest of a
// tracking link is noise to an agent, and the HTML as sent keeps it whole.
func shortLinks(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, val := range v {
			if s, ok := val.(string); ok && k == "text" {
				out[k] = longLink.ReplaceAllStringFunc(s, shortLink)
				continue
			}
			out[k] = shortLinks(val)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, val := range v {
			out[i] = shortLinks(val)
		}
		return out
	}
	return v
}

func shortLink(link string) string {
	if len(link) <= linkMax {
		return link
	}
	u, err := url.Parse(link)
	if err != nil || u.Host == "" {
		return link
	}
	return u.Scheme + "://" + u.Host + "/…"
}

// prepare is a payload of this call's tool as an agent is given it: tidied, reshaped as the tool
// asks, and for an acting tool without what the agent gave it.
func (c *Call) prepare(ctx context.Context, v any, trusted map[string]bool) any {
	var b *accountBook
	if hasAccount(v) {
		b = c.book(ctx)
	}
	v = tidy(v, b)
	if c.reshape != nil {
		v = c.reshape(v)
	}
	if c.tool.Terse {
		v = terse(v, trusted)
	}
	if len(c.tool.Only) > 0 {
		v = only(v, c.tool.Only)
	}
	return v
}
