// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/model"
)

// Bounds on what is read of typed recipients.
const (
	maxTypedBytes   = 100_000
	maxTypedEntries = 1_000
	maxAddressRunes = 320
)

// parseAddress reads one typed address, "a@b.example" or "Name <a@b.example>", separators and
// spaces around it trimmed; false when it is not one address (no "@", no dot after it, spaces,
// control characters or separators inside). RecipientParser.address.
func parseAddress(typed string) (model.Address, bool) {
	trimmed := strings.Trim(typed, ",; \t")
	if trimmed == "" || utf8.RuneCountInString(trimmed) > maxAddressRunes {
		return model.Address{}, false
	}
	name, email := "", trimmed
	if strings.HasSuffix(trimmed, ">") {
		if open := strings.LastIndexByte(trimmed, '<'); open >= 0 {
			name = strings.Trim(trimmed[:open], " \t\"")
			email = trimmed[open+1 : len(trimmed)-1]
		}
	}
	at := strings.LastIndexByte(email, '@')
	if at <= 0 || at == len(email)-1 || !strings.Contains(email[at+1:], ".") {
		return model.Address{}, false
	}
	for _, r := range email {
		if unicode.IsSpace(r) || isControl(r) || strings.ContainsRune("<>,;\"", r) {
			return model.Address{}, false
		}
	}
	for _, r := range name {
		if isControl(r) {
			return model.Address{}, false
		}
	}
	return model.Address{Name: name, Email: email}, true
}

// isControl is a control or format character (Foundation's controlCharacters: Cc and Cf).
func isControl(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }

// splitRecipients reads typed or pasted text as addresses, split at commas, semicolons and line
// breaks outside a quoted name. rest holds every entry that is not an address, as typed (trimmed), in order.
// RecipientParser.split.
func splitRecipients(typed string) (found []model.Address, rest []string) {
	if len(typed) > maxTypedBytes {
		typed = typed[:maxTypedBytes]
	}
	// A separator inside a quoted display name ("Ek, Bo" <bo@example.org>) splits nothing; an
	// unclosed quote holds the rest of the text.
	quoted := false
	pieces := strings.FieldsFunc(typed, func(r rune) bool {
		if r == '"' {
			quoted = !quoted
		}
		return !quoted && (r == ',' || r == ';' || isNewline(r))
	})
	for i, piece := range pieces {
		if i == maxTypedEntries {
			break
		}
		entry := strings.TrimFunc(piece, unicode.IsSpace)
		if entry == "" {
			continue
		}
		if a, ok := parseAddress(entry); ok {
			found = append(found, a)
		} else {
			rest = append(rest, entry)
		}
	}
	return found, rest
}

// recipients are a message's three lists, each address in at most one of them.
type recipients struct {
	to, cc, bcc []model.Address
	taken       map[string]bool
}

func newRecipients() *recipients { return &recipients{taken: map[string]bool{}} }

// add puts the addresses not yet among the recipients on a list.
func (r *recipients) add(list *[]model.Address, people []model.Address) {
	for _, a := range people {
		key := strings.ToLower(a.Email)
		if !r.taken[key] {
			r.taken[key] = true
			*list = append(*list, a)
		}
	}
}

// addTyped reads the request's typed lists and adds them, To, Cc then Bcc; nothing is added when
// an entry is no address.
func (r *recipients) addTyped(to, cc, bcc []string) error {
	var read [3][]model.Address
	for i, typed := range [][]string{to, cc, bcc} {
		for _, entry := range typed {
			found, rest := splitRecipients(entry)
			if len(rest) > 0 {
				return &NotAnAddressError{Entry: rest[0]}
			}
			read[i] = append(read[i], found...)
		}
	}
	r.add(&r.to, read[0])
	r.add(&r.cc, read[1])
	r.add(&r.bcc, read[2])
	return nil
}

// all are the recipients' addresses, To, Cc then Bcc.
func (r *recipients) all() []string {
	var out []string
	for _, list := range [][]model.Address{r.to, r.cc, r.bcc} {
		for _, a := range list {
			out = append(out, a.Email)
		}
	}
	return out
}
