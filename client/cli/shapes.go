// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/protocol"
)

// The answers the CLI shows in a shape of their own: lists as columns, a message as its headers
// and text. Their fields are the protocol's (package protocol); anything else, or an answer
// that does not read as its command's, is shown as JSON.

type address struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (a address) String() string {
	// A name that is only the address again says nothing more.
	if a.Name == "" || strings.EqualFold(strings.TrimSpace(a.Name), strings.TrimSpace(a.Email)) {
		return oneLine(a.Email)
	}
	return oneLine(a.Name) + " <" + oneLine(a.Email) + ">"
}

func (a address) short() string {
	if a.Name != "" {
		return oneLine(a.Name)
	}
	return oneLine(a.Email)
}

func addressList(list []address) string {
	parts := make([]string, 0, len(list))
	for _, a := range list {
		parts = append(parts, a.String())
	}
	return strings.Join(parts, ", ")
}

type foldersAnswer struct {
	Folders []struct {
		ID      string `json:"id"`
		Account string `json:"account"`
		Name    string `json:"name"`
		Path    string `json:"path"`
		Kind    string `json:"kind"`
		Unread  int    `json:"unread"`
	} `json:"folders"`
}

type accountsAnswer struct {
	Accounts []struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Address  string `json:"address"`
		Provider string `json:"provider"`
		Sync     struct {
			State   string `json:"state"`
			Pending int    `json:"pending"`
			Work    []work `json:"work"`
		} `json:"sync"`
	} `json:"accounts"`
}

// work is one piece of the engine's work for an account (protocol.md's activity).
type work struct {
	Kind      string `json:"kind"`
	Folder    string `json:"folder"`
	Done      int    `json:"done"`
	Total     int    `json:"total"`
	PerMinute int    `json:"per_minute"`
	Waiting   string `json:"waiting"`
}

// workKinds are the kinds of work in a person's words.
var workKinds = map[string]string{
	"sync": "syncing", "fetch_ahead": "downloading ahead", "search": "searching the server",
	"queue": "sending changes", "watch": "watching for new mail",
}

// workWaits are what a piece of work waits for in a person's words, as the app says them.
var workWaits = map[string]string{
	"server":  "waiting for the server",
	"backoff": "waiting to try again", "network": "waiting for the network", "setting": "paused by your settings",
	"sign_in": "waiting for you to sign in",
}

// line is the piece of work as one line: what it is, where (the folder by its path in folders,
// left out when it is not there), how far, how fast, and what it waits for.
func (w work) line(folders map[string]string) string {
	parts := []string{cmp.Or(workKinds[w.Kind], oneLine(w.Kind))}
	if name := folders[w.Folder]; w.Folder != "" && name != "" {
		parts = append(parts, "in "+oneLine(name))
	}
	switch {
	case w.Total > 0:
		parts = append(parts, fmt.Sprintf("%d of %d", w.Done, w.Total))
	case w.Done > 0:
		parts = append(parts, fmt.Sprint(w.Done))
	}
	if w.PerMinute > 0 {
		parts = append(parts, fmt.Sprintf("%d a minute", w.PerMinute))
	}
	// A wait for one of the account's connections is work under way, as the app shows it: not said.
	if w.Waiting != "" && w.Waiting != "connection" {
		parts = append(parts, cmp.Or(workWaits[w.Waiting], "waiting for "+oneLine(w.Waiting)))
	}
	return strings.Join(parts, ", ")
}

type readAnswer struct {
	Messages []struct {
		ID            string    `json:"id"`
		Date          time.Time `json:"date"`
		From          address   `json:"from"`
		To            []address `json:"to"`
		Cc            []address `json:"cc"`
		Subject       string    `json:"subject"`
		Text          string    `json:"text"`
		TextShortened bool      `json:"text_shortened"`
		Decryption    string    `json:"decryption"`
		Signature     string    `json:"signature"`
		Signer        string    `json:"signer"`
		Attachments   []struct {
			Index int    `json:"index"`
			Name  string `json:"name"`
			Type  string `json:"type"`
			Size  int    `json:"size"`
		} `json:"attachments"`
	} `json:"messages"`
}

type eventsAnswer struct {
	Events []struct {
		ID         string `json:"id"`
		Occurrence string `json:"occurrence"`
		Start      string `json:"start"`
		End        string `json:"end"`
		AllDay     bool   `json:"all_day"`
		Title      string `json:"title"`
		Place      string `json:"place"`
		Invitation bool   `json:"invitation"`
		Response   string `json:"response"`
	} `json:"events"`
}

type calendarsAnswer struct {
	Calendars []struct {
		ID         string `json:"id"`
		Name       string `json:"name"`
		Account    string `json:"account"`
		Default    bool   `json:"default"`
		ReadOnly   bool   `json:"read_only"`
		Subscribed bool   `json:"subscribed"`
		Failure    string `json:"failure"`
	} `json:"calendars"`
}

type labeled struct {
	Value string `json:"value"`
}

type contactsAnswer struct {
	Contacts []struct {
		ID           string    `json:"id"`
		Account      string    `json:"account"`
		Name         string    `json:"name"`
		Organization string    `json:"organization"`
		Emails       []labeled `json:"emails"`
		Phones       []labeled `json:"phones"`
	} `json:"contacts"`
}

// when is an event's start for a person: a day as it is, a time in the local zone.
func when(text string) string {
	t, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return oneLine(text)
	}
	return t.Local().Format("2006-01-02 15:04")
}

// first is a list's first value, and how many more there are.
func first(list []labeled) string {
	switch len(list) {
	case 0:
		return ""
	case 1:
		return oneLine(list[0].Value)
	}
	return fmt.Sprintf("%s (+%d)", oneLine(list[0].Value), len(list)-1)
}

// shown is whether the payload was shown in its command's shape.
func (r renderer) shown(payload json.RawMessage) bool {
	switch r.command {
	case "mail.list", "mail.thread", "mail.search":
		return r.mailRows(payload)
	case "mail.unread_count":
		// The sentence says it.
		return true
	case "contacts.get", "contacts.create", "contacts.update":
		return r.contactCard(payload)
	case "contacts.books":
		return r.bookRows(payload)
	case "openpgp.keys":
		return r.ownKeys(payload)
	case "smime.certificates":
		return r.ownCertificates(payload)
	case "smime.roots":
		return r.issuers(payload)
	case "setup.items":
		return r.setupItems(payload)
	case "sync.refresh":
		return r.refreshRows(payload)
	case "mail.folders":
		var a foldersAnswer
		if json.Unmarshal(payload, &a) != nil || a.Folders == nil {
			return false
		}
		// The path, so a folder named as another (an Inbox under a folder) is not taken for it,
		// and whose it is.
		r.columns([]string{"ID", "FOLDER", "ACCOUNT", "KIND", "UNREAD"}, len(a.Folders), func(i int) []string {
			f := a.Folders[i]
			name := f.Path
			if name == "" {
				name = f.Name
			}
			return []string{f.ID, cut(oneLine(name), 50), oneLine(r.account(f.Account)), f.Kind, fmt.Sprint(f.Unread)}
		})
	case "accounts.list":
		var a accountsAnswer
		if json.Unmarshal(payload, &a) != nil || a.Accounts == nil {
			return false
		}
		// Numbered, not by id: the number is what a person names an account by (names.Resolver).
		r.columns([]string{"#", "NAME", "ADDRESS", "PROVIDER", "SYNC"}, len(a.Accounts), func(i int) []string {
			acc := a.Accounts[i]
			sync := acc.Sync.State
			if acc.Sync.Pending > 0 {
				sync = strings.TrimSpace(fmt.Sprintf("%s, %d waiting", sync, acc.Sync.Pending))
			}
			return []string{strconv.Itoa(i + 1), oneLine(acc.Name), oneLine(acc.Address), oneLine(acc.Provider), sync}
		})
		// Under the table, each piece of work an account has, by the account's number.
		for i, acc := range a.Accounts {
			for _, w := range acc.Sync.Work {
				fmt.Fprintf(r.out, "%d: %s\n", i+1, w.line(r.folders))
			}
		}
	case "calendar.events", "calendar.search":
		var a eventsAnswer
		if json.Unmarshal(payload, &a) != nil || a.Events == nil {
			return false
		}
		r.columns([]string{"ID", "OCCURRENCE", "START", "TITLE", "PLACE", "ANSWER"}, len(a.Events), func(i int) []string {
			e := a.Events[i]
			start := when(e.Start)
			if e.AllDay {
				start = oneLine(e.Start) + " all day"
			}
			answer := ""
			if e.Invitation {
				answer = answerWords(e.Response)
			}
			return []string{e.ID, oneLine(e.Occurrence), start, cut(oneLine(e.Title), 60), cut(oneLine(e.Place), 30), answer}
		})
	case "calendar.list":
		var a calendarsAnswer
		if json.Unmarshal(payload, &a) != nil || a.Calendars == nil {
			return false
		}
		// Whose each is, and which new events go in.
		r.columns([]string{"ID", "NAME", "ACCOUNT", "STATE"}, len(a.Calendars), func(i int) []string {
			c := a.Calendars[i]
			var state []string
			for _, s := range []struct {
				on   bool
				name string
			}{{c.Default, "default"}, {c.Subscribed, "subscribed"}, {c.ReadOnly, "read-only"}, {c.Failure != "", oneLine(c.Failure)}} {
				if s.on {
					state = append(state, s.name)
				}
			}
			account := ""
			if c.Account != "" {
				account = oneLine(r.account(c.Account))
			}
			return []string{c.ID, cut(oneLine(c.Name), 50), account, strings.Join(state, ", ")}
		})
	case "contacts.search":
		var a contactsAnswer
		if json.Unmarshal(payload, &a) != nil || a.Contacts == nil {
			return false
		}
		people := samePeople(a)
		r.columns([]string{"ID", "NAME", "ORGANIZATION", "EMAIL", "PHONE", "ACCOUNT"}, len(people), func(i int) []string {
			c := a.Contacts[people[i][0]]
			var ids, accounts []string
			for _, at := range people[i] {
				ids = append(ids, a.Contacts[at].ID)
				if acc := oneLine(r.account(a.Contacts[at].Account)); !slices.Contains(accounts, acc) {
					accounts = append(accounts, acc)
				}
			}
			return []string{strings.Join(ids, ","), cut(oneLine(c.Name), 40), cut(oneLine(c.Organization), 30), cut(first(c.Emails), 40),
				cut(first(c.Phones), 20), strings.Join(accounts, ", ")}
		})
	case "mail.read", "mail.attached":
		var a readAnswer
		if json.Unmarshal(payload, &a) != nil || a.Messages == nil {
			return false
		}
		for i, m := range a.Messages {
			if i > 0 {
				fmt.Fprintln(r.out, "\n"+strings.Repeat("─", 40))
			}
			fmt.Fprintln(r.out, "From:    "+m.From.String())
			fmt.Fprintln(r.out, "To:      "+addressList(m.To))
			if len(m.Cc) > 0 {
				fmt.Fprintln(r.out, "Cc:      "+addressList(m.Cc))
			}
			fmt.Fprintln(r.out, "Date:    "+m.Date.Local().Format("Mon 2006-01-02 15:04"))
			fmt.Fprintln(r.out, "Subject: "+oneLine(m.Subject))
			fmt.Fprintln(r.out, "Id:      "+m.ID)
			if facts := protectionLine(m.Decryption, m.Signature, m.Signer); facts != "" {
				fmt.Fprintln(r.out, "Protect: "+facts)
			}
			fmt.Fprintln(r.out)
			fmt.Fprintln(r.out, strings.TrimRight(textBlock(m.Text), "\n"))
			if m.TextShortened {
				fmt.Fprintln(r.out, "[The text is cut here; the rest is not shown.]")
			}
			if len(m.Attachments) > 0 {
				fmt.Fprintln(r.out, "\nAttachments:")
				for _, at := range m.Attachments {
					fmt.Fprintf(r.out, "  %d  %s  (%s, %s)\n", at.Index+1, oneLine(at.Name), oneLine(at.Type), size(at.Size))
				}
			}
		}
	default:
		if eventAnswers[r.command] {
			return r.event(payload)
		}
		return false
	}
	return true
}

// protectionLine is what opening a message through the build's protection found, in one line:
// empty for a message none opened, or one neither encrypted nor signed.
func protectionLine(decryption, signature, signer string) string {
	var parts []string
	if decryption != "" && decryption != "not_encrypted" {
		parts = append(parts, oneLine(decryption))
	}
	if signature != "" && signature != "none" {
		signed := "signature " + oneLine(signature)
		if signer != "" {
			signed += " (" + oneLine(signer) + ")"
		}
		parts = append(parts, signed)
	}
	return strings.Join(parts, "; ")
}

// columns writes a list as aligned columns under their heads; an empty list is no table.
func (r renderer) columns(heads []string, n int, row func(i int) []string) {
	if n == 0 {
		return
	}
	w := tabwriter.NewWriter(r.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, strings.Join(heads, "\t"))
	for i := range n {
		fmt.Fprintln(w, strings.Join(row(i), "\t"))
	}
	_ = w.Flush()
}

// oneLine is someone else's text as one line (protocol.OneLine).
func oneLine(s string) string { return protocol.OneLine(s) }

// textBlock is someone else's text as lines: line breaks and tabs kept, other control characters
// gone.
func textBlock(s string) string {
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\r\n", "\n"), "�")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if protocol.UnsafeToShow(r) {
			return -1
		}
		return r
	}, s)
}

// cut is a text cut at limit characters.
func cut(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit-1]) + "…"
}

// size is a byte count for a person.
func size(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	default:
		return fmt.Sprintf("%d bytes", n)
	}
}

// samePeople groups a list's contacts by person, in the list's order: one person in several
// address books is the same name with an address or a number (its digits) in common.
func samePeople(a contactsAnswer) [][]int {
	var people [][]int
	shares := func(x, y int) bool {
		cx, cy := a.Contacts[x], a.Contacts[y]
		if !strings.EqualFold(strings.TrimSpace(cx.Name), strings.TrimSpace(cy.Name)) {
			return false
		}
		for _, e := range cx.Emails {
			if slices.ContainsFunc(cy.Emails, func(f labeled) bool { return e.Value != "" && strings.EqualFold(e.Value, f.Value) }) {
				return true
			}
		}
		for _, p := range cx.Phones {
			if d := digits(p.Value); d != "" && slices.ContainsFunc(cy.Phones, func(q labeled) bool { return digits(q.Value) == d }) {
				return true
			}
		}
		return false
	}
next:
	for i := range a.Contacts {
		for g := range people {
			if shares(people[g][0], i) {
				people[g] = append(people[g], i)
				continue next
			}
		}
		people = append(people, []int{i})
	}
	return people
}

// digits is a phone number's digits alone.
func digits(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
}
