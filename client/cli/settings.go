// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"cmp"
	"slices"
	"time"

	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/outwright/outwright-engine/client/dates"
	"github.com/outwright/outwright-engine/client/names"
	"strings"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/protocol"
)

const settingsUsage = "usage: outwright settings get [setting] | outwright settings set <setting> <value> (outwright settings get lists them)"

// settingsArgs is whether args are a settings command the CLI knows: get with or without a key,
// or set with a key and a value.
func settingsArgs(args []string) bool {
	switch {
	case len(args) < 2 || args[0] != "settings":
		return false
	case args[1] == "get":
		return len(args) <= 3
	case args[1] == "set":
		return len(args) == 4
	}
	return false
}

// settingField is the part of a snapshot's field the CLI shows.
type settingField struct {
	Key     string          `json:"key"`
	Title   string          `json:"title"`
	Account string          `json:"account"`
	Control string          `json:"control"`
	Value   json.RawMessage `json:"value"`
	Choices []settingChoice `json:"choices"`
}

// settingChoice is one value a setting offers, and its words.
type settingChoice struct {
	Value string `json:"value"`
	Title string `json:"title"`
}

// accountKey is an account's setting's name without the account: signature, gate.send.
func (f settingField) accountKey() string {
	return strings.Replace(f.Key, "."+f.Account, "", 1)
}

// shown is the field's value as a person reads it: its choice's words, on or off, an account by
// its address (byID), the text, or (none).
func (f settingField) shown(byID map[string]string) string {
	var text string
	if json.Unmarshal(f.Value, &text) == nil {
		for _, c := range f.Choices {
			if c.Value == text && c.Title != "" {
				return oneLine(c.Title)
			}
		}
	}
	return inWords(f.Value, byID)
}

// offered is the field's choices as a person says them; on and off for a toggle.
func (f settingField) offered(byID map[string]string) []string {
	var out []string
	for _, c := range f.Choices {
		switch {
		case c.Title != "":
			out = append(out, oneLine(c.Title))
		case byID[c.Value] != "":
			out = append(out, byID[c.Value])
		default:
			out = append(out, oneLine(c.Value))
		}
	}
	if len(out) == 0 && (string(f.Value) == "true" || string(f.Value) == "false") {
		out = []string{"on", "off"}
	}
	if f.Key == doNotDisturb {
		out = []string{"a day or time: friday 17:00, '2026-12-04 08:00'; none to end it"}
	}
	return out
}

// doNotDisturb is the setting whose value is a time.
const doNotDisturb = "do_not_disturb"

// valueFor is the value a person's word gives the field: on and off for a toggle, a choice by its
// value or its words (an account by its address), a day or time for Do Not Disturb, else the text.
// A word that is none of a select's choices is an error naming them.
func (f settingField) valueFor(word string, byID map[string]string) (json.RawMessage, error) {
	quoted := func(s string) json.RawMessage { b, _ := json.Marshal(s); return b }
	switch {
	case f.Control == "toggle" || string(f.Value) == "true" || string(f.Value) == "false":
		switch strings.ToLower(word) {
		case "on", "yes", "true":
			return json.RawMessage("true"), nil
		case "off", "no", "false":
			return json.RawMessage("false"), nil
		}
		return nil, fmt.Errorf("%s takes on or off", f.Key)
	case len(f.Choices) > 0:
		for _, c := range f.Choices {
			if strings.EqualFold(c.Value, word) || c.Title != "" && strings.EqualFold(c.Title, word) || strings.EqualFold(byID[c.Value], word) {
				return quoted(c.Value), nil
			}
		}
		return nil, fmt.Errorf("%s takes %s", f.Key, strings.Join(f.offered(byID), ", "))
	case f.Key == doNotDisturb:
		if word == "" || strings.EqualFold(word, "none") {
			return quoted(""), nil
		}
		wall, err := dates.Parse(word, now())
		if err != nil {
			return nil, fmt.Errorf("%s: %v", f.Key, err)
		}
		at, err := wallTime(wall)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", f.Key, err)
		}
		return quoted(at.Format(time.RFC3339)), nil
	}
	return quoted(word), nil
}

// wallTime is a day or a wall time as the command line reads them, as a moment in the local zone; a
// day is its start.
func wallTime(text string) (time.Time, error) {
	if t, err := time.ParseInLocation(protocol.WallTime, text, time.Local); err == nil {
		return t, nil
	}
	return time.ParseInLocation(time.DateOnly, text, time.Local)
}

// snapshot is the daemon's settings, every field.
func snapshot(ctx context.Context, conn Conn) ([]settingField, error) {
	resp, err := conn.Settings(ctx, protocol.SettingsRequest{Operation: protocol.SettingsGet})
	if err != nil {
		return nil, err
	}
	var snap struct {
		Fields []settingField `json:"fields"`
	}
	if err := json.Unmarshal(resp.Snapshot, &snap); err != nil {
		return nil, fmt.Errorf("the daemon's settings do not read: %w", err)
	}
	return snap.Fields, nil
}

// runSettings speaks the daemon's settings control (protocol.md, "Settings control") for the
// general settings: get lists them, or answers one's value, in words; set sends one, its value as
// valueFor reads it. An account's settings are the account's (accounts get, accounts set).
func runSettings(ctx context.Context, conn Conn, args []string, r renderer) int {
	byID := accountsByID(ctx, conn)
	fields, err := snapshot(ctx, conn)
	if err != nil {
		return settingsFailed(err, r)
	}
	var general []settingField
	for _, f := range fields {
		if f.Account == "" {
			general = append(general, f)
		}
	}
	named := func(key string) (settingField, int) {
		for _, f := range general {
			if f.Key == key {
				return f, exitDone
			}
		}
		for _, f := range fields {
			if f.Account != "" && f.Key == keyWithIDs(key, addressesByID(byID)) {
				fmt.Fprintln(r.err, "outwright: that is an account's setting: outwright accounts get <account> lists them, outwright accounts set <account> <setting> <value> changes one")
				return settingField{}, exitUsage
			}
		}
		fmt.Fprintf(r.err, "outwright: no setting %q; outwright settings get lists them\n", oneLine(key))
		return settingField{}, exitFailed
	}
	switch {
	case args[1] == "set":
		f, code := named(args[2])
		if code != exitDone {
			return code
		}
		return setSetting(ctx, conn, f, args[2], args[3], byID, r)
	case len(args) == 3:
		f, code := named(args[2])
		if code != exitDone {
			return code
		}
		if r.json {
			r.payload(f.Value)
		} else {
			fmt.Fprintln(r.out, f.shown(byID))
		}
		return exitDone
	}
	if r.json {
		b, _ := json.Marshal(map[string]any{"fields": general})
		r.payload(b)
		return exitDone
	}
	settingRows(r, general, byID, func(f settingField) string { return f.Key })
	return exitDone
}

// settingRows writes settings as rows: what each is, its value and its choices in words, and the
// name to set it by.
func settingRows(r renderer, fields []settingField, byID map[string]string, name func(settingField) string) {
	r.columns([]string{"SETTING", "VALUE", "CHOICES", "NAME TO SET IT BY"}, len(fields), func(i int) []string {
		f := fields[i]
		return []string{oneLine(f.Title), cut(f.shown(byID), 40), cut(strings.Join(f.offered(byID), ", "), 70), oneLine(name(f))}
	})
}

// setSetting sends one setting's value, as the word gives it, and says what it is now.
func setSetting(ctx context.Context, conn Conn, f settingField, said, word string, byID map[string]string, r renderer) int {
	value, err := f.valueFor(word, byID)
	if err != nil {
		fmt.Fprintln(r.err, "outwright:", err)
		return exitUsage
	}
	resp, err := conn.Settings(ctx, protocol.SettingsRequest{Operation: protocol.SettingsSet, Key: f.Key, Value: value})
	if err != nil {
		return settingsFailed(err, r)
	}
	if r.json {
		r.payload(resp.Value)
		return exitDone
	}
	f.Value = resp.Value
	fmt.Fprintf(r.out, "%s is now %s.\n", oneLine(said), f.shown(byID))
	return exitDone
}

// addressesByID is byID turned round: each account's id by its address.
func addressesByID(byID map[string]string) map[string]string {
	out := make(map[string]string, len(byID))
	for id, address := range byID {
		out[strings.ToLower(address)] = id
	}
	return out
}

// accountSettings are the settings of the account id, each by its name without the account.
func accountSettings(fields []settingField, id string) []settingField {
	var out []settingField
	for _, f := range fields {
		if f.Account == id {
			out = append(out, f)
		}
	}
	return out
}

// inWords is a setting's value as a person reads it: on, off, a number, an account by its address
// (byID), the text, or (none).
func inWords(v json.RawMessage, byID map[string]string) string {
	switch s := strings.TrimSpace(string(v)); s {
	case "true":
		return "on"
	case "false":
		return "off"
	case `""`, "null", "":
		return "(none)"
	}
	var text string
	if json.Unmarshal(v, &text) == nil {
		if address, isAccount := byID[text]; isAccount {
			return address
		}
		return oneLine(text)
	}
	return oneLine(string(v))
}

// accountAddresses is each account's id by its address; empty when the daemon does not say.
func accountAddresses(ctx context.Context, conn Conn) map[string]string {
	ids := map[string]string{}
	end, err := conn.Run(ctx, protocol.CommandRequest{Command: "accounts.list", Params: map[string]string{}}, nil)
	var list struct {
		Accounts []struct {
			ID      string `json:"id"`
			Address string `json:"address"`
		} `json:"accounts"`
	}
	if err != nil || end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &list) != nil {
		return ids
	}
	for _, a := range list.Accounts {
		if a.Address != "" && a.ID != "" {
			ids[strings.ToLower(a.Address)] = a.ID
		}
	}
	return ids
}

// workInFolders is whether an accounts.list answer has a piece of work in a folder.
func workInFolders(payload json.RawMessage) bool {
	var a accountsAnswer
	if json.Unmarshal(payload, &a) != nil {
		return false
	}
	for _, acc := range a.Accounts {
		for _, w := range acc.Sync.Work {
			if w.Folder != "" {
				return true
			}
		}
	}
	return false
}

// foldersByID is each folder's path (its name when it has none) by its id; empty when the daemon
// does not say.
func foldersByID(ctx context.Context, conn Conn) map[string]string {
	out := map[string]string{}
	end, err := conn.Run(ctx, protocol.CommandRequest{Command: "mail.folders", Params: map[string]string{}}, nil)
	var a foldersAnswer
	if err != nil || end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &a) != nil {
		return out
	}
	for _, f := range a.Folders {
		out[f.ID] = cmp.Or(f.Path, f.Name)
	}
	return out
}

// accountsByID is each account's address by its id; empty when the daemon does not say.
func accountsByID(ctx context.Context, conn Conn) map[string]string {
	out := map[string]string{}
	for address, id := range accountAddresses(ctx, conn) {
		out[id] = address
	}
	return out
}

// keyWithIDs is a setting's key with an account named by its address put back as its id: the
// parts between dots, an address's own dots kept by matching the longest address.
func keyWithIDs(key string, ids map[string]string) string {
	lower := strings.ToLower(key)
	if len(lower) != len(key) {
		return key
	}
	best := ""
	for address := range ids {
		if strings.Contains(lower, "."+address) || strings.HasPrefix(lower, address+".") {
			if len(address) > len(best) {
				best = address
			}
		}
	}
	if best == "" {
		return key
	}
	i := strings.Index(lower, best)
	return key[:i] + ids[best] + key[i+len(best):]
}

// settingsFailed shows a refused settings control: with its code as a command's failure is shown.
func settingsFailed(err error, r renderer) int {
	var ce *client.ControlError
	if errors.As(err, &ce) {
		return r.end(protocol.Event{Type: protocol.TypeError, Code: ce.Code, Msg: ce.Msg})
	}
	return r.fail(err)
}

// takesSetting is whether accounts.set takes the setting word itself (name, imap, password, …).
func takesSetting(cat protocol.Catalog, word string) bool {
	for _, c := range cat.Commands {
		if c.Name == "accounts.set" {
			return slices.ContainsFunc(c.Params, func(p protocol.Param) bool { return p.CLISetting && optionName(p) == word })
		}
	}
	return true
}

// runAccountSetting is accounts set <account> <setting> <value> for one of the account's
// settings: the setting by its name without the account, the value every word after it.
func runAccountSetting(ctx context.Context, conn Conn, args []string, r renderer) int {
	params := map[string]string{"account": args[2]}
	resolver := names.Resolver{Run: conn, Numbers: true}
	account := protocol.Command{Params: []protocol.Param{{Name: "account", Kind: protocol.KindID, Of: protocol.OfAccount}}}
	if err := resolver.Resolve(ctx, account, params); err != nil {
		fmt.Fprintln(r.err, "outwright: accounts set:", err)
		return exitUsage
	}
	byID := accountsByID(ctx, conn)
	fields, err := snapshot(ctx, conn)
	if err != nil {
		return settingsFailed(err, r)
	}
	mine := accountSettings(fields, params["account"])
	for _, f := range mine {
		if f.accountKey() == args[3] {
			return setSetting(ctx, conn, f, args[3], strings.Join(args[4:], " "), byID, r)
		}
	}
	fmt.Fprintf(r.err, "outwright: accounts set: no setting %q; outwright accounts get %s lists them\n", oneLine(args[3]), shellWord(args[2]))
	return exitUsage
}

// showAccountSettings writes the account's settings after it, each by the name accounts set takes.
func showAccountSettings(ctx context.Context, conn Conn, id string, r renderer) {
	fields, err := snapshot(ctx, conn)
	if err != nil {
		return
	}
	mine := accountSettings(fields, id)
	if len(mine) == 0 {
		return
	}
	fmt.Fprintln(r.out, "\nSettings:")
	settingRows(r, mine, accountsByID(ctx, conn), func(f settingField) string { return f.accountKey() })
}
