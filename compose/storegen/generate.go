// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package storegen fills a store with a generated mailbox of any size: invented people at
// example.org, threads, folders, bodies and sealed mail, the same for the same Options. The
// engine's speed tests and the apps' sample mode measure on it; nothing of anyone's mail is in it.
// It writes through the store's own write methods, as sync does, so whatever the store keeps on
// write is kept for it too.
package storegen

import (
	"context"
	"fmt"
	"html"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// Options says what Generate makes.
type Options struct {
	// Messages is how many messages are made, the second copies of mail kept in two folders
	// beside them.
	Messages int
	// Accounts is how many accounts the messages are spread over; at least one.
	Accounts int
	// Seed makes the mailbox: the same seed, the same mail.
	Seed int64
	// BodiesShare is the share of messages held with their body (0 to 1), the rest headers only.
	BodiesShare float64
	// Until is the date of the newest mail; zero is 2026-12-01 12:00 UTC.
	Until time.Time
}

// Most a generation makes, so a mistaken figure cannot fill a disk.
const (
	maxMessages = 5_000_000
	maxAccounts = 50
	// maxThread is the longest thread made.
	maxThread = 40
	// chunk is how many messages are written at a time, in date order.
	chunk = 500
	// bodyGroup is how many bodies are kept at a time (the store's own group bound).
	bodyGroup = 200
	// span is how far back the oldest mail goes.
	span = 3 * 365 * 24 * time.Hour
)

// folders are each account's folders: Inbox, Sent, Archive, two of the owner's own, Drafts, Trash
// and Junk.
var folders = []struct {
	path string
	kind model.FolderKind
}{
	{"INBOX", model.FolderInbox}, {"Sent", model.FolderSent}, {"Archive", model.FolderArchive},
	{"Projects", model.FolderOther}, {"Receipts", model.FolderOther},
	{"Drafts", model.FolderDrafts}, {"Trash", model.FolderTrash}, {"Junk", model.FolderJunk},
}

// Folder places, by their index in folders.
const (
	inbox = iota
	sent
	archive
	projects
	receipts
	drafts
	trash
	junk
)

// message is one generated message, before it is written.
type message struct {
	account    int
	folder     int
	row        model.MessageRow
	body       bool
	text       string
	sealed     bool
	attachment bool
	// html is a body written as most mail is: HTML beside its plain text.
	html bool
}

// Generate fills s with the mailbox o says: Accounts accounts at example.org, each with its
// folders, and Messages messages over them in threads of 1 to 40, a share with bodies, some
// sealed, some kept in two folders as one mail. s should hold no accounts yet.
func Generate(ctx context.Context, s *store.Store, o Options) error {
	n := min(max(o.Messages, 0), maxMessages)
	accounts := min(max(o.Accounts, 1), maxAccounts)
	until := o.Until
	if until.IsZero() {
		until = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	}
	g := &generator{rnd: rand.New(rand.NewPCG(uint64(o.Seed), 0x6f757477)), seed: o.Seed, until: until,
		bodies: min(max(o.BodiesShare, 0), 1)}
	g.people = g.makePeople(1500)

	ids := make([]model.AccountID, accounts)
	owners := make([]model.Address, accounts)
	held := make([][]model.FolderID, accounts)
	for i := range accounts {
		ids[i] = g.accountID()
		owners[i] = model.Address{Name: fmt.Sprintf("Owner %d", i+1), Email: fmt.Sprintf("owner%d@example.org", i+1)}
		a := model.NewAccount(ids[i], owners[i].Email,
			model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"},
			model.Endpoint{Host: "mail.example.org", Port: 465, Security: "tls"})
		a.DisplayName, a.Label, a.SortOrder = owners[i].Name, owners[i].Name, i
		if err := s.SaveAccount(ctx, a); err != nil {
			return fmt.Errorf("storegen: account: %w", err)
		}
		given := make([]model.Folder, 0, len(folders))
		for _, f := range folders {
			given = append(given, model.Folder{Account: a.ID, Path: f.path, Name: f.path, Kind: f.kind, UIDValidity: 1,
				IsFavorite: f.kind == model.FolderInbox || f.kind == model.FolderSent, Delimiter: "/"})
		}
		if err := s.ReplaceFolders(ctx, a.ID, given); err != nil {
			return fmt.Errorf("storegen: folders: %w", err)
		}
		list, err := s.Folders(ctx, a.ID)
		if err != nil {
			return fmt.Errorf("storegen: folders: %w", err)
		}
		held[i] = make([]model.FolderID, len(folders))
		for _, f := range list {
			for k, want := range folders {
				if f.Path == want.path {
					held[i][k] = f.ID
				}
			}
		}
	}

	all := g.makeMessages(n, ids, owners)
	// Written oldest first, as a mailbox fills.
	slices.SortStableFunc(all, func(a, b message) int { return a.row.Date.Compare(b.row.Date) })
	uids := make([][]uint32, accounts)
	for i := range uids {
		uids[i] = make([]uint32, len(folders))
	}
	for from := 0; from < len(all); from += chunk {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := write(ctx, s, all[from:min(from+chunk, len(all))], held, uids); err != nil {
			return err
		}
	}
	return nil
}

// write keeps one chunk of messages: their rows folder by folder, then their bodies.
func write(ctx context.Context, s *store.Store, part []message, held [][]model.FolderID, uids [][]uint32) error {
	type place struct{ account, folder int }
	var order []place
	byFolder := map[place][]int{}
	for i := range part {
		p := place{part[i].account, part[i].folder}
		if _, seen := byFolder[p]; !seen {
			order = append(order, p)
		}
		byFolder[p] = append(byFolder[p], i)
	}
	ids := make([]model.MessageID, len(part))
	for _, p := range order {
		index := byFolder[p]
		rows := make([]model.MessageRow, len(index))
		for k, i := range index {
			uids[p.account][p.folder]++
			part[i].row.UID = uids[p.account][p.folder]
			rows[k] = part[i].row
		}
		got, err := s.UpsertMessages(ctx, held[p.account][p.folder], rows)
		if err != nil {
			return fmt.Errorf("storegen: messages: %w", err)
		}
		for k, id := range got {
			if k < len(index) {
				ids[index[k]] = id
			}
		}
	}
	// The attachments as the structure a sync reads names them, held or not: the file beside the
	// text (raw).
	lists := map[model.MessageID][]store.Attachment{}
	for i, m := range part {
		if m.attachment && ids[i] != 0 {
			lists[ids[i]] = []store.Attachment{{Section: "2", Type: "text/plain", Name: "notes.txt", Size: len(previewOf(m.text))}}
		}
	}
	if err := s.SetAttachmentLists(ctx, lists); err != nil {
		return fmt.Errorf("storegen: attachments: %w", err)
	}
	var bodies []store.BodyWrite
	for i, m := range part {
		if !m.body || ids[i] == 0 {
			continue
		}
		facts := store.BodyFacts{IndexText: m.text, Read: true, HasAttachment: m.attachment}
		if m.sealed {
			facts.Protected, facts.Decrypted = true, true
			facts.Subject, facts.Preview = m.row.Subject, m.row.Preview
		}
		bodies = append(bodies, store.BodyWrite{ID: ids[i], Raw: raw(m), Facts: facts})
	}
	for from := 0; from < len(bodies); from += bodyGroup {
		if err := s.SetBodies(ctx, bodies[from:min(from+bodyGroup, len(bodies))]); err != nil {
			return fmt.Errorf("storegen: bodies: %w", err)
		}
	}
	return nil
}

// raw is the message as its server would hold it: its header and its text.
func raw(m message) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s <%s>\r\n", m.row.From.Name, m.row.From.Email)
	for _, to := range m.row.To {
		fmt.Fprintf(&b, "To: %s <%s>\r\n", to.Name, to.Email)
	}
	fmt.Fprintf(&b, "Subject: %s\r\nDate: %s\r\nMessage-ID: %s\r\n", m.row.Subject, m.row.Date.Format(time.RFC1123Z), m.row.MessageIDHeader)
	if len(m.row.References) > 0 {
		fmt.Fprintf(&b, "In-Reply-To: %s\r\nReferences: %s\r\n", m.row.References[0], strings.Join(m.row.References, " "))
	}
	b.WriteString("MIME-Version: 1.0\r\n")
	text := strings.ReplaceAll(m.text, "\n", "\r\n")
	if m.html {
		const boundary = "gen-alternative"
		b.WriteString("Content-Type: multipart/alternative; boundary=\"" + boundary + "\"\r\n\r\n")
		b.WriteString("--" + boundary + "\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n")
		b.WriteString(text)
		b.WriteString("\r\n--" + boundary + "\r\nContent-Type: text/html; charset=utf-8\r\n\r\n")
		b.WriteString(strings.ReplaceAll(htmlOf(m.row.Subject, m.text), "\n", "\r\n"))
		b.WriteString("\r\n--" + boundary + "--\r\n")
		return []byte(b.String())
	}
	if !m.attachment {
		b.WriteString("Content-Type: text/plain; charset=utf-8\r\n\r\n")
		b.WriteString(text)
		b.WriteString("\r\n")
		return []byte(b.String())
	}
	// A text and a small file beside it.
	const boundary = "gen-boundary"
	b.WriteString("Content-Type: multipart/mixed; boundary=\"" + boundary + "\"\r\n\r\n")
	b.WriteString("--" + boundary + "\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n")
	b.WriteString(text)
	b.WriteString("\r\n--" + boundary + "\r\nContent-Type: text/plain; charset=utf-8; name=\"notes.txt\"\r\n" +
		"Content-Disposition: attachment; filename=\"notes.txt\"\r\n\r\n")
	b.WriteString(previewOf(m.text))
	b.WriteString("\r\n--" + boundary + "--\r\n")
	return []byte(b.String())
}

// generator is one generation's random source and what it has made so far.
type generator struct {
	rnd    *rand.Rand
	seed   int64
	until  time.Time
	bodies float64
	people []model.Address
	// threads and mails number what has been made, for their ids.
	threads, mails int
}

// accountID is an account id from the generation's random source, shaped as the store's own.
func (g *generator) accountID() model.AccountID {
	var b [16]byte
	for i := range b {
		b[i] = byte(g.rnd.UintN(256))
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return model.AccountID(fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]))
}

func (g *generator) makePeople(n int) []model.Address {
	out := make([]model.Address, 0, n)
	for i := range n {
		given, family := pick(g.rnd, givenNames), pick(g.rnd, familyNames)
		out = append(out, model.Address{Name: given + " " + family,
			Email: fmt.Sprintf("%s.%s%d@example.org", strings.ToLower(given), strings.ToLower(family), i)})
	}
	return out
}

// threadSize is how many messages a new thread gets: most one, some long, none over maxThread.
func (g *generator) threadSize() int {
	switch r := g.rnd.Float64(); {
	case r < 0.5:
		return 1
	case r < 0.97:
		return min(maxThread, 2+int(g.rnd.ExpFloat64()*3))
	default:
		return 20 + g.rnd.IntN(maxThread-20+1)
	}
}

// makeMessages makes n messages in threads, and the second copies of some.
func (g *generator) makeMessages(n int, accounts []model.AccountID, owners []model.Address) []message {
	out := make([]message, 0, n+n/20)
	oldest := g.until.Add(-span)
	for made := 0; made < n; {
		size := min(g.threadSize(), n-made)
		a := g.rnd.IntN(len(accounts))
		g.threads++
		thread := model.ThreadID(fmt.Sprintf("gen-%d-%d", g.seed, g.threads))
		folder := inbox
		switch r := g.rnd.Float64(); {
		case r < 0.15:
			folder = archive
		case r < 0.25:
			folder = projects
		case r < 0.32:
			folder = receipts
		case r < 0.34:
			folder = trash
		case r < 0.35:
			folder = junk
		case r < 0.36:
			folder = drafts
		}
		// A thread leans Focused or Other, its messages mixed.
		otherShare := 0.1
		if g.rnd.Float64() < 0.3 {
			otherShare = 0.7
		}
		subject := sentence(g.rnd, 3+g.rnd.IntN(5))
		correspondent := g.people[g.rnd.IntN(len(g.people))]
		date := oldest.Add(time.Duration(g.rnd.Int64N(int64(span))))
		var refs []string
		for k := range size {
			g.mails++
			m := message{account: a, folder: folder}
			from, to := correspondent, owners[a]
			if k > 0 && g.rnd.Float64() < 0.3 {
				from, to = owners[a], correspondent
				m.folder = sent
			}
			date = date.Add(time.Duration(g.rnd.Int64N(int64(48 * time.Hour))))
			if date.After(g.until) {
				date = g.until.Add(-time.Duration(g.rnd.Int64N(int64(time.Hour))))
			}
			subj := subject
			if k > 0 {
				subj = "Re: " + subject
			}
			class := model.InboxFocused
			if g.rnd.Float64() < otherShare {
				class = model.InboxOther
			}
			m.body = g.rnd.Float64() < g.bodies
			m.attachment = g.rnd.Float64() < 0.1
			m.sealed = g.rnd.Float64() < 0.01
			// Most mail is HTML: seven in ten bodies, chosen by number so the random source (and so
			// the rest of the mailbox) is the same as before.
			m.html = !m.attachment && !m.sealed && g.mails%10 < 7
			var preview string
			if m.body {
				m.text = text(g.rnd, 300+g.rnd.IntN(16_000))
				preview = previewOf(m.text)
			} else {
				preview = previewOf(sentence(g.rnd, 30))
			}
			recent := g.until.Sub(date) < 30*24*time.Hour
			id := fmt.Sprintf("<gen.%d.%d@example.org>", g.seed, g.mails)
			m.row = model.MessageRow{
				Account: accounts[a], Thread: thread, From: from, To: []model.Address{to},
				Subject: subj, Preview: preview, Date: date,
				IsRead:    !recent && g.rnd.Float64() < 0.95 || recent && g.rnd.Float64() < 0.5,
				IsFlagged: g.rnd.Float64() < 0.03, HasAttachment: m.attachment, InboxClass: class,
				MessageIDHeader: id, References: slices.Clone(refs), Size: 2000 + len(m.text),
				IsProtected: m.sealed, IsDecrypted: m.sealed,
			}
			refs = append(refs, id)
			if g.rnd.Float64() < 0.04 && m.folder != sent && m.folder != archive {
				// The same mail kept in the Archive too, as a server with ids across folders gives it.
				m.row.EmailID = fmt.Sprintf("gen-%d-%d", g.seed, g.mails)
				twin := m
				twin.folder, twin.body, twin.text = archive, false, ""
				twin.row.References = slices.Clone(m.row.References)
				out = append(out, twin)
			}
			out = append(out, m)
			made++
		}
	}
	return out
}

// htmlOf is text laid out as a newsletter is: a styled head, a table of columns, the paragraphs
// and a footer, with the inline styles and nested tables mail clients send.
func htmlOf(subject, text string) string {
	var b strings.Builder
	b.WriteString("<!DOCTYPE html>\n<html><head><meta charset=\"utf-8\"><style>body{margin:0;font-family:Helvetica,Arial,sans-serif}" +
		".wrap{max-width:640px;margin:0 auto}td{padding:8px 12px;vertical-align:top}.foot{color:#888;font-size:11px}</style></head>\n")
	b.WriteString("<body><table class=\"wrap\" width=\"100%\" cellpadding=\"0\" cellspacing=\"0\" role=\"presentation\">\n")
	fmt.Fprintf(&b, "<tr><td style=\"background:#24476b;color:#fff;font-size:22px;font-weight:bold\">%s</td></tr>\n", html.EscapeString(subject))
	b.WriteString("<tr><td><table width=\"100%\" role=\"presentation\"><tr>")
	for i := range 3 {
		fmt.Fprintf(&b, "<td width=\"33%%\" style=\"border:1px solid #dde3ea;border-radius:6px\"><b>Part %d</b><br><span style=\"color:#555\">%s</span></td>",
			i+1, html.EscapeString(previewOf(text)))
	}
	b.WriteString("</tr></table></td></tr>\n")
	for _, paragraph := range strings.Split(text, "\n\n") {
		fmt.Fprintf(&b, "<tr><td><p style=\"font-size:15px;line-height:1.5;color:#222\">%s</p></td></tr>\n", html.EscapeString(paragraph))
	}
	b.WriteString("<tr><td class=\"foot\">You get this because you asked for it. <a href=\"https://example.org/leave\">Leave the list</a></td></tr>\n")
	b.WriteString("</table></body></html>")
	return b.String()
}

// previewOf is a list's line of text: its start on one line.
func previewOf(text string) string {
	line := []rune(strings.ReplaceAll(text, "\n", " "))
	return string(line[:min(len(line), 200)])
}

func pick(rnd *rand.Rand, list []string) string { return list[rnd.IntN(len(list))] }

// sentence is n invented words, the first capitalised.
func sentence(rnd *rand.Rand, n int) string {
	words := make([]string, max(n, 1))
	for i := range words {
		words[i] = pick(rnd, vocabulary)
	}
	words[0] = strings.ToUpper(words[0][:1]) + words[0][1:]
	return strings.Join(words, " ")
}

// text is about size bytes of invented paragraphs.
func text(rnd *rand.Rand, size int) string {
	var b strings.Builder
	for b.Len() < size {
		b.WriteString(sentence(rnd, 6+rnd.IntN(14)))
		b.WriteString(". ")
		if rnd.IntN(5) == 0 {
			b.WriteString("\n\n")
		}
	}
	return b.String()
}

var givenNames = []string{
	"Alva", "Bo", "Cecilia", "David", "Ebba", "Frans", "Greta", "Hugo", "Ines", "Jonas", "Klara", "Leo",
	"Maja", "Nils", "Olivia", "Pelle", "Rut", "Sixten", "Tove", "Ulf", "Vera", "Wilma", "Axel", "Elsa",
}

var familyNames = []string{
	"Ek", "Berg", "Lind", "Holm", "Strand", "Dahl", "Sjö", "Lund", "Nord", "Ås", "Hed", "Björk", "Falk", "Gran",
}

// vocabulary is the words of the invented text, common and rare alike.
var vocabulary = []string{
	"meeting", "report", "budget", "plan", "garden", "invoice", "order", "trip", "train", "ticket", "review",
	"draft", "summary", "agenda", "minutes", "project", "spring", "autumn", "winter", "summer", "office",
	"kitchen", "board", "member", "team", "release", "version", "update", "notice", "reminder", "question",
	"answer", "thanks", "welcome", "lunch", "dinner", "coffee", "weekend", "monday", "friday", "morning",
	"evening", "school", "class", "course", "lesson", "book", "chapter", "letter", "parcel", "delivery",
	"payment", "receipt", "account", "bank", "loan", "house", "flat", "repair", "window", "door", "roof",
	"paint", "colour", "photo", "picture", "album", "music", "concert", "theatre", "film", "match", "game",
	"football", "tennis", "swim", "run", "walk", "forest", "lake", "island", "boat", "harbour", "bridge",
	"road", "city", "village", "market", "shop", "price", "offer", "discount", "newsletter", "subscription",
	"the", "and", "with", "for", "about", "from", "this", "that", "will", "would", "could", "should",
	"please", "today", "tomorrow", "yesterday", "soon", "later", "again", "before", "after", "between",
	"quarterly", "figures", "schedule", "deadline", "contract", "proposal", "estimate", "approval", "sketch",
	"kvartal", "sommarstuga", "midsommar", "fika", "lagom", "älg", "smörgås", "räksmörgås", "kanelbulle",
	"zephyr", "quokka", "xylophone", "juniper", "obsidian", "marzipan", "pumpernickel", "vellum",
}
