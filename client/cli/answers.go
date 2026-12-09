// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/outwright/outwright-engine/protocol"
)

// cards are the changes whose answer is shown whole: what was made or changed, read back.
var cards = map[string]bool{"contacts.create": true, "contacts.update": true}

// sentenceAlone is whether a command's answer is its sentence alone: a change of any class,
// unless its answer is the thing made or changed, shown as a card.
func (r renderer) sentenceAlone() bool {
	if eventAnswers[r.command] || cards[r.command] {
		return false
	}
	for _, c := range r.cat.Commands {
		if c.Name == r.command {
			return c.Class != protocol.ClassRead
		}
	}
	return false
}

// dateTime is a time as a person reads it in a list: in the local zone, the year only when it is
// not this year's (protocol.Moment).
func dateTime(t time.Time) string {
	return protocol.Moment(t, now(), time.Local)
}

// mailRows writes messages as rows: when, from whom, about what, how it stands, and whose.
func (r renderer) mailRows(payload json.RawMessage) bool {
	var a struct {
		Messages []struct {
			ID             string    `json:"id"`
			Account        string    `json:"account"`
			Date           time.Time `json:"date"`
			From           address   `json:"from"`
			Subject        string    `json:"subject"`
			Unread         bool      `json:"unread"`
			Flagged        bool      `json:"flagged"`
			HasAttachments bool      `json:"has_attachments"`
			ThreadCount    int       `json:"thread_count"`
		} `json:"messages"`
	}
	if json.Unmarshal(payload, &a) != nil || a.Messages == nil {
		return false
	}
	r.columns([]string{"ID", "DATE", "FROM", "SUBJECT", "STATE", "ACCOUNT"}, len(a.Messages), func(i int) []string {
		m := a.Messages[i]
		var state []string
		for _, s := range []struct {
			on   bool
			name string
		}{{m.Unread, "unread"}, {m.Flagged, "flagged"}, {m.HasAttachments, "attachment"}, {m.ThreadCount > 1, fmt.Sprintf("%d in conversation", m.ThreadCount)}} {
			if s.on {
				state = append(state, s.name)
			}
		}
		account := ""
		if m.Account != "" {
			account = oneLine(r.account(m.Account))
		}
		return []string{m.ID, dateTime(m.Date), cut(m.From.short(), 30), cut(oneLine(m.Subject), 60), strings.Join(state, ", "), account}
	})
	return true
}

// phoneLabels are a number's labels as a person says them (vCard's TYPE, as the protocol carries it).
var phoneLabels = map[string]string{"cell": "mobile", "voice": "phone", "fax": "fax", "pager": "pager", "home": "home", "work": "work"}

// contactCard writes one contact: names and company, addresses, numbers with their labels, its
// book by name and its account, its note in its lines.
func (r renderer) contactCard(payload json.RawMessage) bool {
	var a struct {
		Contact *struct {
			ID           string `json:"id"`
			Account      string `json:"account"`
			Book         string `json:"book"`
			Name         string `json:"name"`
			Organization string `json:"organization"`
			JobTitle     string `json:"job_title"`
			Note         string `json:"note"`
			Emails       []struct {
				Label string `json:"label"`
				Value string `json:"value"`
			} `json:"emails"`
			Phones []struct {
				Label string `json:"label"`
				Value string `json:"value"`
			} `json:"phones"`
		} `json:"contact"`
	}
	if json.Unmarshal(payload, &a) != nil || a.Contact == nil {
		return false
	}
	c := a.Contact
	fmt.Fprintln(r.out, oneLine(c.Name))
	w := tabwriter.NewWriter(r.out, 0, 4, 2, ' ', 0)
	line := func(label, value string) {
		if value != "" {
			fmt.Fprintf(w, "  %s:\t%s\n", label, value)
		}
	}
	line("Company", oneLine(c.Organization))
	line("Job title", oneLine(c.JobTitle))
	for _, e := range c.Emails {
		line("Email", strings.TrimSpace(oneLine(e.Value)+" "+labelWords(e.Label, nil)))
	}
	for _, p := range c.Phones {
		line("Phone", strings.TrimSpace(oneLine(p.Value)+" "+labelWords(p.Label, phoneLabels)))
	}
	line("Book", oneLine(r.book(c.Book)))
	line("Account", oneLine(r.account(c.Account)))
	line("Id", c.ID)
	_ = w.Flush()
	if note := strings.TrimSpace(textBlock(c.Note)); note != "" {
		fmt.Fprintln(r.out, "\nNote:")
		for _, l := range strings.Split(note, "\n") {
			fmt.Fprintln(r.out, "  "+strings.TrimRight(l, " \t"))
		}
	}
	return true
}

// labelWords is a label in parentheses as a person says it; empty for none.
func labelWords(label string, words map[string]string) string {
	label = strings.ToLower(strings.TrimSpace(label))
	if label == "" {
		return ""
	}
	if w, ok := words[label]; ok {
		label = w
	}
	return "(" + oneLine(label) + ")"
}

// book is how an address book is shown: by its name, its id when the daemon did not say it.
func (r renderer) book(id string) string {
	if name, ok := r.books[id]; ok {
		return name
	}
	return id
}

// books writes the address books: name, account, and what they come over in words.
func (r renderer) bookRows(payload json.RawMessage) bool {
	var a struct {
		Books []struct {
			ID      string `json:"id"`
			Account string `json:"account"`
			Name    string `json:"name"`
			Via     string `json:"via"`
		} `json:"books"`
	}
	if json.Unmarshal(payload, &a) != nil || a.Books == nil {
		return false
	}
	r.columns([]string{"ID", "NAME", "ACCOUNT", "COMES OVER"}, len(a.Books), func(i int) []string {
		b := a.Books[i]
		return []string{b.ID, cut(oneLine(b.Name), 50), oneLine(r.account(b.Account)), viaWords(b.Via)}
	})
	return true
}

// viaWords is how an account's calendars or contacts come over, as a person names it.
func viaWords(via string) string {
	switch strings.ToLower(via) {
	case "caldav":
		return "CalDAV"
	case "carddav":
		return "CardDAV"
	case "graph":
		return "Microsoft Graph"
	}
	return oneLine(via)
}

// ownKeys writes each account's OpenPGP keys: on or off, and each key's fingerprint, state and
// whether it is published.
func (r renderer) ownKeys(payload json.RawMessage) bool {
	var a struct {
		Own []struct {
			Account string `json:"account"`
			Address string `json:"address"`
			Enabled bool   `json:"enabled"`
			Keys    []struct {
				Fingerprint string `json:"fingerprint"`
				State       string `json:"state"`
				Published   string `json:"published"`
			} `json:"keys"`
		} `json:"own"`
	}
	if json.Unmarshal(payload, &a) != nil || a.Own == nil {
		return false
	}
	type row struct{ address, on, key, state, published string }
	var rows []row
	for _, o := range a.Own {
		on := "off"
		if o.Enabled {
			on = "on"
		}
		if len(o.Keys) == 0 {
			rows = append(rows, row{oneLine(o.Address), on, "no key", "", ""})
		}
		for _, k := range o.Keys {
			rows = append(rows, row{oneLine(o.Address), on, oneLine(k.Fingerprint), oneLine(k.State), oneLine(strings.ReplaceAll(k.Published, "_", " "))})
		}
	}
	r.columns([]string{"ADDRESS", "OPENPGP", "KEY", "STATE", "PUBLISHED"}, len(rows), func(i int) []string {
		x := rows[i]
		return []string{x.address, x.on, x.key, x.state, x.published}
	})
	return true
}

// ownCertificates writes each account's S/MIME certificates: on or off, and each one's
// fingerprint, when it ends, and whether it can be used.
func (r renderer) ownCertificates(payload json.RawMessage) bool {
	var a struct {
		Own []struct {
			Address      string `json:"address"`
			On           bool   `json:"on"`
			Certificates []struct {
				Fingerprint string    `json:"fingerprint"`
				NotAfter    time.Time `json:"not_after"`
				HasKey      bool      `json:"has_key"`
				Revoked     bool      `json:"revoked"`
			} `json:"certificates"`
		} `json:"own"`
	}
	if json.Unmarshal(payload, &a) != nil || a.Own == nil {
		return false
	}
	type row struct{ address, on, cert, ends, state string }
	var rows []row
	for _, o := range a.Own {
		on := "off"
		if o.On {
			on = "on"
		}
		if len(o.Certificates) == 0 {
			rows = append(rows, row{oneLine(o.Address), on, "no certificate", "", ""})
		}
		for _, c := range o.Certificates {
			state := "usable"
			switch {
			case c.Revoked:
				state = "revoked"
			case !c.NotAfter.IsZero() && c.NotAfter.Before(time.Now()):
				state = "expired"
			case !c.HasKey:
				state = "no private key"
			}
			ends := ""
			if !c.NotAfter.IsZero() {
				ends = c.NotAfter.Local().Format(time.DateOnly)
			}
			rows = append(rows, row{oneLine(o.Address), on, oneLine(c.Fingerprint), ends, state})
		}
	}
	r.columns([]string{"ADDRESS", "S/MIME", "CERTIFICATE", "ENDS", "STATE"}, len(rows), func(i int) []string {
		x := rows[i]
		return []string{x.address, x.on, x.cert, x.ends, x.state}
	})
	return true
}

// issuers writes the organisations' certificate issuers, one line each; none says nothing beyond
// the answer's sentence.
func (r renderer) issuers(payload json.RawMessage) bool {
	var a struct {
		Accounts []struct {
			Address string `json:"address"`
			Roots   []struct {
				Fingerprint string `json:"fingerprint"`
				Subject     string `json:"subject"`
				Trusted     bool   `json:"trusted"`
				Waiting     int    `json:"waiting"`
			} `json:"roots"`
		} `json:"accounts"`
	}
	if json.Unmarshal(payload, &a) != nil || a.Accounts == nil {
		return false
	}
	type row struct{ address, issuer, fingerprint, state string }
	var rows []row
	for _, acc := range a.Accounts {
		for _, root := range acc.Roots {
			state := "trusted"
			if !root.Trusted {
				state = fmt.Sprintf("waiting for your answer (%d certificates)", root.Waiting)
			}
			rows = append(rows, row{oneLine(acc.Address), cut(oneLine(root.Subject), 50), oneLine(root.Fingerprint), state})
		}
	}
	r.columns([]string{"ACCOUNT", "ISSUER", "FINGERPRINT", "STATE"}, len(rows), func(i int) []string {
		x := rows[i]
		return []string{x.address, x.issuer, x.fingerprint, x.state}
	})
	return true
}

// itemWords are a setup's kinds of item as a person names them.
var itemWords = map[string]string{"account": "account", "calendar": "subscribed calendar", "ownKey": "your OpenPGP key",
	"contactKey": "someone's OpenPGP key", "addressSettings": "an address's settings", "part": "other"}

// setupItems writes what a setup carries, each item once, its kind in words.
func (r renderer) setupItems(payload json.RawMessage) bool {
	var a struct {
		Items []struct {
			Kind  string `json:"kind"`
			Label string `json:"label"`
		} `json:"items"`
	}
	if json.Unmarshal(payload, &a) != nil || a.Items == nil {
		return false
	}
	type row struct{ kind, label string }
	var rows []row
	for _, it := range a.Items {
		kind := itemWords[it.Kind]
		if kind == "" {
			kind = oneLine(it.Kind)
		}
		x := row{kind, oneLine(it.Label)}
		if !slices.Contains(rows, x) {
			rows = append(rows, x)
		}
	}
	r.columns([]string{"WHAT", "WHICH"}, len(rows), func(i int) []string { return []string{rows[i].kind, rows[i].label} })
	return true
}

// refreshRows writes the accounts a refresh brought in step: each by its address, how it stands,
// and what waits for its server.
func (r renderer) refreshRows(payload json.RawMessage) bool {
	var a struct {
		Accounts []struct {
			ID      string `json:"id"`
			State   string `json:"state"`
			Pending int    `json:"pending"`
			Area    string `json:"area"`
		} `json:"accounts"`
	}
	if json.Unmarshal(payload, &a) != nil || a.Accounts == nil {
		return false
	}
	r.columns([]string{"ACCOUNT", "STATE", "WAITING FOR THE SERVER"}, len(a.Accounts), func(i int) []string {
		acc := a.Accounts[i]
		state := oneLine(acc.State)
		if acc.Area != "" {
			state += " (" + oneLine(acc.Area) + ")"
		}
		waiting := ""
		if acc.Pending > 0 {
			waiting = fmt.Sprintf("%d changes", acc.Pending)
		}
		return []string{oneLine(r.account(acc.ID)), state, waiting}
	})
	return true
}

// outcomeWords are why a message could not take a change, as a person reads it.
var outcomeWords = map[string]string{
	"no_folder":        "its account has no such folder",
	"folder_ambiguous": "its account has several folders of that name; give the folder's path",
	"use_delete":       "that is the Trash: use outwright mail delete",
	"not_found":        "there is no such message",
	"not_editable":     "it cannot be changed",
}

// failedOutcomes writes, after a change's sentence, each message it could not change and why.
func (r renderer) failedOutcomes(payload json.RawMessage) {
	var a struct {
		Results []struct {
			ID      string `json:"id"`
			Outcome string `json:"outcome"`
			Code    string `json:"code"`
		} `json:"results"`
	}
	if json.Unmarshal(payload, &a) != nil {
		return
	}
	for _, o := range a.Results {
		if o.Outcome == "ok" || o.Outcome == "" {
			continue
		}
		why := outcomeWords[o.Code]
		if why == "" {
			why = "it could not be done (" + oneLine(o.Code) + ")"
		}
		fmt.Fprintf(r.out, "  %s: %s\n", oneLine(o.ID), why)
	}
}
