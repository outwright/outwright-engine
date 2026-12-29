// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/protocol"
)

func init() { _ = Register(findEvents, findContacts, overview) }

var findEvents = Tool{
	Name: "find_events", Brief: "events in a range, a search, one event, an invitation", Title: "Find events", Class: protocol.ClassRead,
	Summary: "The calendar: events in a range (this week when no range is given), a search, one event in full, " +
		"or the invitation a message carries.",
	Params: []protocol.Param{
		{Name: "from", Kind: protocol.KindDate, Help: "From this day or time"},
		{Name: "to", Kind: protocol.KindDate, Help: "Until this day or time"},
		{Name: "calendars", Kind: protocol.KindIDs, Help: "Only these calendars, as overview names them"},
		{Name: "query", Kind: protocol.KindString, Help: "Words an event's title, place, notes or people hold"},
		{Name: "id", Kind: protocol.KindID, Help: "One event in full, such as e123"},
		{Name: "occurrence", Kind: protocol.KindString, Help: "With id, one occurrence of a repeating event, as a list names it"},
		{Name: "invitation", Kind: protocol.KindID, Help: "The invitation this message carries, such as m123"},
		limitParam,
	},
	Uses: []string{"calendar.events", "calendar.search", "calendar.event", "calendar.invitation"},
	Call: func(ctx context.Context, c *Call) *sdk.CallToolResult {
		switch {
		case c.Has("invitation"):
			return c.AnswerNamed(ctx, "calendar.invitation", map[string]string{"message": c.Arg("invitation")}, map[string]string{"message": "invitation"})
		case c.Has("id"):
			return c.Answer(ctx, "calendar.event", c.pick("id", "occurrence"))
		case c.Has("query") && (c.Has("from") || c.Has("to")):
			// Every occurrence in the range that matches, a changed one too; a search gives one row
			// per event and knows no range.
			return c.Answer(ctx, "calendar.events", c.pick("query", "from", "to", "calendars", "limit"))
		case c.Has("query"):
			// Words alone, or with calendars, are all time.
			return c.Answer(ctx, "calendar.search", c.pick("query", "calendars", "limit"))
		}
		return c.Answer(ctx, "calendar.events", c.pick("from", "to", "calendars", "limit"))
	},
}

var findContacts = Tool{
	Name: "find_contacts", Brief: "search contacts, an address book, one contact", Title: "Find contacts", Class: protocol.ClassRead,
	Summary: "Contacts: a search by name, address or company, an address book's contacts, one contact in full, or its photo.",
	Params: []protocol.Param{
		{Name: "query", Kind: protocol.KindString, Help: "A name, an address or a company, such as anna"},
		{Name: "books", Kind: protocol.KindIDs, Help: "Only these address books, as overview names them"},
		{Name: "id", Kind: protocol.KindID, Help: "One contact in full, such as k123"},
		{Name: "photo", Kind: protocol.KindBool, Default: protocol.BoolNo, Help: "With id, the contact's photo"},
		limitParam,
	},
	Uses: []string{"contacts.search", "contacts.list", "contacts.get", "contacts.photo"},
	Call: func(ctx context.Context, c *Call) *sdk.CallToolResult {
		switch {
		case c.Has("id") && c.Yes("photo"):
			return c.Answer(ctx, "contacts.photo", c.pick("id"))
		case c.Has("id"):
			return c.Answer(ctx, "contacts.get", c.pick("id"))
		case c.Has("query") && !c.Has("books"):
			return c.Answer(ctx, "contacts.search", c.pick("query", "limit"))
		}
		return c.Answer(ctx, "contacts.list", c.pick("query", "books", "limit"))
	},
}

// pick are the arguments named that were given.
func (c *Call) pick(names ...string) map[string]string {
	out := map[string]string{}
	for _, n := range names {
		if c.Has(n) {
			out[n] = c.Arg(n)
		}
	}
	return out
}

// The overview's parts.
const (
	partAccounts    = "accounts"
	partAccount     = "account"
	partProvider    = "provider"
	partSettings    = "settings"
	partSync        = "sync"
	partOpenPGP     = "openpgp"
	partSMIME       = "smime"
	partSetup       = "setup"
	partJournal     = "journal"
	partDiagnostics = "diagnostics"
	partAbout       = "about"
)

var overview = Tool{
	Name: "overview", Brief: "the accounts, folders, calendars, address books; settings, sync, keys, diagnostics", Title: "Overview", Class: protocol.ClassRead,
	Summary: "The owner's setup: the accounts (the default marked) with every folder, calendar and address book; " +
		"or one part: an account in full, the settings, what the engine is doing and what waits for a server or conflicts, keys and certificates, " +
		"setup items, the diagnostics journal, which Outwright this is.",
	Params: []protocol.Param{
		{Name: "part", Kind: protocol.KindString, Default: partAccounts,
			Choices: []string{partAccounts, partAccount, partProvider, partSettings, partSync, partOpenPGP, partSMIME,
				partSetup, partJournal, partDiagnostics, partAbout},
			Help: "accounts; account: one in full (with account); provider: who serves an address (with email); settings; " +
				"sync: what the engine is doing for each account, what waits for a server and what conflicts; openpgp, smime: keys and certificates; setup: what a setup holds; " +
				"journal; diagnostics: a report to send the maker; about"},
		{Name: "account", Kind: protocol.KindString, Help: "An account by its id, address or name"},
		{Name: "address", Kind: protocol.KindString, Help: "With openpgp or smime: an address's keys"},
		{Name: "email", Kind: protocol.KindString, Help: "With provider: the address"},
		{Name: "fingerprint", Kind: protocol.KindString, Help: "With smime: who signed with this certificate"},
		limitParam,
	},
	Uses: []string{"accounts.list", "mail.folders", "calendar.list", "contacts.books",
		"accounts.get", "accounts.addresses", "accounts.addresses.suggest", "accounts.check", "accounts.autoreplies", "accounts.provider",
		"mail.pending", "calendar.pending", "contacts.pending", "calendar.conflicts", "contacts.conflicts",
		"openpgp.keys", "openpgp.exposure", "smime.certificates", "smime.roots", "smime.signer",
		"setup.items", "diagnostics.journal", "diagnostics.export", "about"},
	Needs: map[string]string{"part=openpgp": "openpgp.keys", "part=smime": "smime.certificates"},
	Call: func(ctx context.Context, c *Call) *sdk.CallToolResult {
		account := c.Arg("account")
		switch c.Arg("part") {
		case partAccount:
			if account == "" {
				return failed("say which account: account, its id, address or name")
			}
			id := map[string]string{"id": account}
			return c.gather(ctx, nil, part{key: "details", command: "accounts.get", params: id, optional: false}, part{key: "addresses_used", command: "accounts.addresses", params: id, optional: true},
				part{key: "addresses_suggested", command: "accounts.addresses.suggest", params: id, optional: true}, part{key: "connection", command: "accounts.check", params: id, optional: true},
				part{key: "automatic_replies", command: "accounts.autoreplies", params: map[string]string{"account": account}, optional: true})
		case partProvider:
			return c.Answer(ctx, "accounts.provider", c.pick("email"))
		case partSettings:
			return c.settings(ctx)
		case partSync:
			return c.sync(ctx, account)
		case partOpenPGP:
			pieces := []part{{key: "keys", command: "openpgp.keys", params: c.pick("account", "address")}}
			if account != "" {
				pieces = append(pieces, part{key: "exposure", command: "openpgp.exposure", params: c.pick("account"), optional: true})
			}
			return c.gather(ctx, nil, pieces...)
		case partSMIME:
			if c.Has("fingerprint") {
				return c.Answer(ctx, "smime.signer", c.pick("fingerprint"))
			}
			return c.gather(ctx, nil, part{key: "certificates", command: "smime.certificates", params: c.pick("account", "address"), optional: false},
				part{key: "roots", command: "smime.roots", params: c.pick("account"), optional: true})
		case partSetup:
			return c.Answer(ctx, "setup.items", nil)
		case partJournal:
			return c.Answer(ctx, "diagnostics.journal", c.pick("limit"))
		case partDiagnostics:
			return c.Answer(ctx, "diagnostics.export", nil)
		case partAbout:
			return c.Answer(ctx, "about", nil)
		}
		return c.accounts(ctx)
	},
}

// part is one command's answer in a tool's answer made of several, under its own key ("": its
// fields merged into the answer).
type part struct {
	key, command string
	params       map[string]string
	// optional is a part the answer goes on without when it fails: what it could not read is
	// named under not_read instead.
	optional bool
	// have is the part's answer already read, with the fields it trusts; nil to run its command.
	have    any
	trusted map[string]bool
}

// composite is an answer made of several commands' answers, each top-level field framed by its
// own command's trust when the answer is shaped: after any cut into pages, so a piece of a long
// text is framed whole, and never by another command's trust.
type composite struct {
	out   map[string]any
	trust map[string]framing
}

// framing is how one top-level field is framed: by trusted, and when nested (a command's whole
// answer under a key of the tool's own) never kept whole for its key's name.
type framing struct {
	trusted map[string]bool
	nested  bool
	// rows frames, in each item of the field's list, a field of these names by its own trust (an
	// account's folders by the folders' command).
	rows map[string]map[string]bool
}

func newComposite() *composite {
	return &composite{out: map[string]any{}, trust: map[string]framing{}}
}

// own sets a field of the tool's own (an id it chose): not framed.
func (c *composite) own(key string, v any) {
	c.out[key] = v
	c.trust[key] = framing{trusted: map[string]bool{key: true}}
}

// merge sets every field of a command's answer, framed by that command's trust.
func (c *composite) merge(v any, trusted map[string]bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	for k, val := range m {
		c.out[k] = val
		c.trust[k] = framing{trusted: trusted}
	}
}

// nest sets a command's whole answer under key, framed by that command's trust.
func (c *composite) nest(key string, v any, trusted map[string]bool) {
	c.out[key] = v
	c.trust[key] = framing{trusted: trusted, nested: true}
}

// frame is the framer shape applies to each page of the answer.
func (c *composite) frame(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return frame(v, nil)
	}
	out := make(map[string]any, len(m))
	for k, val := range m {
		f := c.trust[k]
		switch {
		case f.rows != nil:
			out[k] = frameRows(val, f)
		case !f.nested && f.trusted[k] && plain(val):
			// A trusted name lets a value through, never an object (frame).
			out[k] = val
		default:
			out[k] = frame(val, f.trusted)
		}
	}
	return out
}

// frameRows frames a list of items by f: each field named in f.rows by its own trust, the rest by
// f.trusted.
func frameRows(v any, f framing) any {
	items, ok := v.([]any)
	if !ok {
		return frame(v, f.trusted)
	}
	out := make([]any, len(items))
	for i, item := range items {
		m, isMap := item.(map[string]any)
		if !isMap {
			out[i] = frame(item, f.trusted)
			continue
		}
		marked := markedUntrusted(m)
		fm := make(map[string]any, len(m))
		for k, val := range m {
			switch sub, has := f.rows[k]; {
			case has:
				fm[k] = frame(val, sub)
			case f.trusted[k] && !marked[k] && plain(val):
				fm[k] = val
			default:
				fm[k] = frame(val, f.trusted)
			}
		}
		out[i] = fm
	}
	return out
}

func (c *Call) shapedComposite(ctx context.Context, comp *composite, text string) *sdk.CallToolResult {
	return answerPayload(comp.out, text, c.cursor, func(v any) any { return c.prepare(ctx, v, nil) }, comp.frame)
}

// gather runs the pieces and answers them together, with extra (our own values) beside them.
func (c *Call) gather(ctx context.Context, extra map[string]any, pieces ...part) *sdk.CallToolResult {
	comp := newComposite()
	for k, v := range extra {
		comp.own(k, v)
	}
	var notRead []any
	for _, p := range pieces {
		v, trusted, res := p.have, p.trusted, (*sdk.CallToolResult)(nil)
		if v == nil {
			v, trusted, res = c.payload(ctx, p.command, p.params)
		}
		if res != nil && p.optional {
			// The daemon's words may carry a server's: framed as someone else's (not_read is
			// trusted by nothing).
			notRead = append(notRead, p.command+": "+resultText(res))
			continue
		}
		if res != nil {
			return res
		}
		if p.key != "" {
			comp.nest(p.key, v, trusted)
			continue
		}
		comp.merge(v, trusted)
	}
	if len(notRead) > 0 {
		comp.out["not_read"] = notRead
	}
	return c.shapedComposite(ctx, comp, "")
}

// payload is a command's answer as data with the fields it trusts, or the tool result to answer
// instead when it failed. The data is not framed yet: the answer it goes into frames it.
func (c *Call) payload(ctx context.Context, command string, p map[string]string) (any, map[string]bool, *sdk.CallToolResult) {
	end, err := c.Run(ctx, command, p)
	secrets := c.secretsFor(command)
	if errors.Is(err, errUnknownOutcome) {
		return nil, nil, failed(errUnknownOutcome.Error() + ".")
	}
	if errors.Is(err, client.ErrMismatch) {
		return nil, nil, failed(err.Error() + ".")
	}
	if err != nil {
		return nil, nil, failed("the daemon did not answer: " + secrets.Text(err.Error()))
	}
	end = secrets.Event(end)
	if end.Type != protocol.TypeResult {
		return nil, nil, answer(end, c.cursor, nil, c.use, nil)
	}
	var v any
	if len(end.Payload) > 0 && json.Unmarshal(end.Payload, &v) != nil {
		return nil, nil, failed("the daemon's answer could not be read")
	}
	return v, trustedFields(slices.Concat(c.command(command).Trusted, end.Trusted)), nil
}

// accounts is the overview: every account once, the default marked, each with its folders,
// calendars and address books.
func (c *Call) accounts(ctx context.Context) *sdk.CallToolResult {
	list, listTrusted, res := c.payload(ctx, "accounts.list", nil)
	if res != nil {
		return res
	}
	c.known = bookOf(list)
	if raw, err := json.Marshal(list); err == nil {
		c.accountsRead = raw
	}
	def := ""
	if fields, err := c.snapshot(ctx); err == nil {
		for _, f := range fields {
			if f["key"] == "default_account" {
				def, _ = f["value"].(string)
			}
		}
	}
	accts := rowsOf(list, "accounts")
	if def == "" && len(accts) > 0 {
		// The engine's own rule: no default set is the first account.
		def, _ = accts[0]["id"].(string)
	}
	byID := map[string]map[string]any{}
	for _, a := range accts {
		id, _ := a["id"].(string)
		if c.known.label[id] != id {
			// Named by its address, which the row carries already.
			delete(a, "id")
		}
		byID[id] = a
	}
	comp := newComposite()
	comp.own("default_account", def)
	rows := map[string]map[string]bool{}
	var notRead []any
	for _, p := range []struct{ key, command string }{{"folders", "mail.folders"}, {"calendars", "calendar.list"}, {"books", "contacts.books"}} {
		v, trusted, res := c.payload(ctx, p.command, nil)
		if res != nil {
			// The daemon's words may carry a server's: framed as someone else's.
			notRead = append(notRead, p.command+": "+resultText(res))
			continue
		}
		rows[p.key] = trusted
		var elsewhere []any
		for _, r := range rowsOf(v, p.key) {
			for _, k := range []string{"name", "path"} {
				if n, ok := r[k].(string); ok && len(n) > nameMax {
					// A name a server made huge would leave no room for the other rows.
					r[k] = n[:boundary(n, nameMax)] + "…"
				}
			}
			id, _ := r["account"].(string)
			a, ok := byID[id]
			if !ok {
				elsewhere = append(elsewhere, r)
				continue
			}
			delete(r, "account")
			if p.key == "folders" && r["kind"] == "other" {
				delete(r, "kind")
			}
			list, _ := a[p.key].([]any)
			a[p.key] = append(list, r)
		}
		if len(elsewhere) > 0 {
			comp.nest(p.key, elsewhere, trusted)
		}
	}
	out := make([]any, len(accts))
	for i, a := range accts {
		out[i] = a
	}
	comp.out["accounts"] = out
	comp.trust["accounts"] = framing{trusted: listTrusted, nested: true, rows: rows}
	if len(notRead) > 0 {
		comp.out["not_read"] = notRead
	}
	return c.shapedComposite(ctx, comp, "")
}

// nameMax is the longest name of a folder, calendar or address book the overview gives whole.
const nameMax = 200

// rowsOf are the objects of a payload's list field.
func rowsOf(v any, key string) []map[string]any {
	m, _ := v.(map[string]any)
	list, _ := m[key].([]any)
	var out []map[string]any
	for _, item := range list {
		if r, ok := item.(map[string]any); ok {
			out = append(out, r)
		}
	}
	return out
}

// settingsReader is a daemon connection that reads the settings.
type settingsReader interface {
	Settings(ctx context.Context, req protocol.SettingsRequest) (protocol.SettingsResponse, error)
}

var errNoSettings = errors.New("this daemon connection does not read settings")

// snapshot is the settings an agent may see: every field but what agents may do.
func (c *Call) snapshot(ctx context.Context) ([]map[string]any, error) {
	r, ok := c.d.(settingsReader)
	if !ok {
		return nil, errNoSettings
	}
	resp, err := r.Settings(ctx, protocol.SettingsRequest{Operation: protocol.SettingsGet})
	if err != nil {
		return nil, err
	}
	var snap struct {
		Fields []map[string]any `json:"fields"`
	}
	if err := json.Unmarshal(resp.Snapshot, &snap); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(snap.Fields, gateField), nil
}

// gateField is a field of what agents may do, however its key is written: never shown to one.
func gateField(f map[string]any) bool {
	key, _ := f["key"].(string)
	group, _ := f["group"].(string)
	key = strings.ToLower(strings.TrimSpace(key))
	return strings.HasPrefix(key, "gate.") || strings.HasPrefix(key, "agents.") || strings.EqualFold(strings.TrimSpace(group), "agents")
}

// settings are every setting once, the owner's all of them (titles, values, choices, signatures),
// so none is framed: a setting each account has is described once, and each account gives only
// its values, by the setting's key without the account, one account an item of a list that pages.
// An account in a key is named by its address.
func (c *Call) settings(ctx context.Context) *sdk.CallToolResult {
	fields, err := c.snapshot(ctx)
	if err != nil {
		return failed("the settings could not be read: " + err.Error())
	}
	var common, perAccount []any
	described := map[string]bool{}
	values := map[string]map[string]any{}
	for _, f := range fields {
		account, _ := f["account"].(string)
		key, _ := f["key"].(string)
		label := c.book(ctx).label[account]
		if label == "" {
			label = account
		}
		base, isOwn := strings.CutSuffix(key, "."+account)
		if account == "" || !isOwn {
			if before, after, perAddress := strings.Cut(key, "."+account+"/"); account != "" && perAddress {
				g := make(map[string]any, len(f))
				for k, v := range f {
					g[k] = v
				}
				g["key"] = before + "." + label + "/" + after
				f = g
			}
			common = append(common, f)
			continue
		}
		if !described[base] {
			described[base] = true
			d := make(map[string]any, len(f))
			for k, v := range f {
				if k != "account" && k != "value" {
					d[k] = v
				}
			}
			d["key"] = base
			common = append(common, d)
		}
		v := values[label]
		if v == nil {
			v = map[string]any{"account": account}
			values[label] = v
			perAccount = append(perAccount, v)
		}
		v[base] = f["value"]
	}
	payload := map[string]any{"fields": common}
	text := ""
	if len(perAccount) > 0 {
		payload["accounts"] = perAccount
		text = "An account's own setting is changed by its key and the account's address, such as signature.me@example.org."
	}
	return answerPayload(payload, text, c.cursor, func(v any) any { return c.prepare(ctx, v, nil) }, func(v any) any { return v })
}

// sync is what the engine is doing, what waits for a server and what conflicts, for one account
// or each.
func (c *Call) sync(ctx context.Context, account string) *sdk.CallToolResult {
	// An account named by its address or name is its id, as accounts.list gives it.
	if id, ok := c.book(ctx).lookup(account); account != "" && ok {
		account = id
	}
	list, _, res := c.payload(ctx, "accounts.list", nil)
	if res != nil {
		return res
	}
	var accounts []string
	// work is each account's work now, for those that have any (an account at rest is left out).
	var work []any
	if m, ok := list.(map[string]any); ok {
		if accts, ok := m["accounts"].([]any); ok {
			for _, a := range accts {
				am, ok := a.(map[string]any)
				if !ok {
					continue
				}
				id, ok := am["id"].(string)
				if !ok || account != "" && id != account {
					continue
				}
				accounts = append(accounts, id)
				if sync, ok := am["sync"].(map[string]any); ok {
					if pieces, ok := sync["work"].([]any); ok && len(pieces) > 0 {
						work = append(work, map[string]any{"account": id, "work": pieces})
					}
				}
			}
		}
	}
	if account != "" && len(accounts) == 0 {
		accounts = []string{account}
	}
	comp := newComposite()
	if len(work) > 0 {
		// The work is the engine's own: its kinds, folders, counts and waits.
		comp.nest("work", work, map[string]bool{"account": true, "kind": true, "folder": true, "waiting": true})
	}
	for _, kind := range []string{"calendar", "contacts"} {
		var per []any
		var trusted map[string]bool
		for _, a := range accounts {
			v, t, res := c.payload(ctx, kind+".pending", map[string]string{"account": a})
			if res != nil {
				return res
			}
			trusted = t
			if waitsForNothing(tidy(v, nil)) {
				// Nothing waits for this account.
				continue
			}
			per = append(per, map[string]any{"account": a, "pending": v})
		}
		if len(per) == 0 {
			continue
		}
		// Each entry's account is an id (ours or the agent's own); what is pending is the
		// command's, framed by its trust, never kept whole for its key's name.
		t := map[string]bool{"account": true}
		for k := range trusted {
			if k != "pending" {
				t[k] = true
			}
		}
		comp.nest(kind+"_pending", per, t)
	}
	mail := map[string]string{}
	if account != "" {
		mail["account"] = account
	}
	for _, p := range []part{{key: "mail_pending", command: "mail.pending", params: mail}, {key: "calendar_conflicts", command: "calendar.conflicts"},
		{key: "contacts_conflicts", command: "contacts.conflicts"}} {
		v, t, res := c.payload(ctx, p.command, p.params)
		if res != nil {
			return res
		}
		comp.nest(p.key, v, t)
	}
	text := ""
	if waitsForNothing(tidy(comp.out, nil)) {
		text = "Nothing waits for a server and nothing conflicts."
	}
	return c.shapedComposite(ctx, comp, text)
}

// resultText is a result's text, as an agent reads it.
func resultText(r *sdk.CallToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		if t, ok := c.(*sdk.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}
