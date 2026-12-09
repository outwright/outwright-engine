// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/model"
)

// QueryGrammar is the search language in one paragraph, as an agent's instructions carry it.
const QueryGrammar = `A search is words and keys, separated by spaces; every one must match. ` +
	`Words search the subject, the people and the text. Keys: from:<name or address>, to:<name or address>, ` +
	`subject:<words>, after:<YYYY-MM-DD> (mail on or after that day), before:<YYYY-MM-DD> (mail before that day), ` +
	`folder:<a kind such as inbox, sent, drafts, archive or trash, or a folder's name; Junk is never searched>, account:<an account's ` +
	`name or address>, is:unread, is:read, is:flagged, is:focused, is:other (the Inbox's Focused or Other, ` +
	`everything while you have Focused off) and has:attachment. from:, to: and subject: may be given more ` +
	`than once. Double quotes group words into one value or one phrase: from:"Bo Ek", "quarterly report". ` +
	`A word followed by a colon is a key, so text holding a colon is quoted ("10:30" aside). A key that is not ` +
	`one of these is an error, never ignored. There is no "not": a word or key with a leading minus ` +
	`(-folder:trash) is an error.`

// Bounds on a search.
const (
	maxQueryBytes = 4_096
	maxQueryTerms = 64
)

// The search language's errors.
var (
	// ErrUnknownKey: the search has a key the language does not know (UnknownKeyError names it).
	ErrUnknownKey = errors.New("mail: unknown search key")
	// ErrBadValue: a key's value is none it takes (a date that is no date, is:big, an empty from:).
	ErrBadValue = errors.New("mail: a search key's value is not one it takes")
	// ErrNegation: a term starts with a minus, which the language does not take for "not".
	ErrNegation = errors.New(`mail: the search has no "not": leave out the term with a leading minus, or say what to keep (folder:inbox)`)
	// ErrQueryTooLong: the search is past maxQueryBytes or maxQueryTerms.
	ErrQueryTooLong = errors.New("mail: the search is too long")
)

// UnknownKeyError names the key a search used that the language does not know, as typed.
type UnknownKeyError struct{ Key string }

func (e *UnknownKeyError) Error() string {
	return "mail: unknown search key " + strconv.Quote(e.Key)
}

// Is makes it an ErrUnknownKey.
func (e *UnknownKeyError) Is(target error) bool { return target == ErrUnknownKey }

// Query is a search as read. A nil pointer is a condition not asked for.
type Query struct {
	// Text is the words searched for everywhere, quoted phrases among them, joined by spaces.
	Text              string
	From, To, Subject []string
	After, Before     *time.Time
	Folder            string
	Unread, Flagged   *bool
	HasAttachment     *bool
	Account           string
	// Class keeps only Focused or Other mail, while Focused is on; "" is either.
	Class model.InboxClass
	// People keeps the mail of any of these whole addresses, as Direction says: from them, to or
	// copied to them, or either (DirectionAny). The language has no key for it; a client gives it
	// apart.
	People    []string
	Direction Direction
}

// term is one word of a search, its key when it has one.
type term struct {
	key, value string
	hasKey     bool
}

// ParseQuery reads a search (QueryGrammar). Dates are days in the local zone.
func ParseQuery(s string) (Query, error) {
	if len(s) > maxQueryBytes {
		return Query{}, ErrQueryTooLong
	}
	terms, err := queryTerms(s)
	if err != nil {
		return Query{}, err
	}
	var q Query
	var words []string
	for _, t := range terms {
		if !t.hasKey {
			words = append(words, t.value)
			continue
		}
		if err := q.take(t); err != nil {
			return Query{}, err
		}
	}
	q.Text = strings.Join(words, " ")
	return q, nil
}

// take sets the condition one keyed term asks for.
func (q *Query) take(t term) error {
	key := strings.ToLower(t.key)
	if t.value == "" {
		if _, known := keys[key]; known {
			return ErrBadValue
		}
	}
	switch key {
	case "from":
		q.From = append(q.From, t.value)
	case "to":
		q.To = append(q.To, t.value)
	case "subject":
		q.Subject = append(q.Subject, t.value)
	case "folder":
		q.Folder = t.value
	case "account":
		q.Account = t.value
	case "after", "before":
		d, err := time.ParseInLocation("2006-01-02", t.value, time.Local)
		if err != nil {
			return ErrBadValue
		}
		if key == "after" {
			q.After = &d
		} else {
			q.Before = &d
		}
	case "is":
		on, off := true, false
		switch strings.ToLower(t.value) {
		case "unread":
			q.Unread = &on
		case "read":
			q.Unread = &off
		case "flagged":
			q.Flagged = &on
		case "focused":
			q.Class = model.InboxFocused
		case "other":
			q.Class = model.InboxOther
		default:
			return ErrBadValue
		}
	case "has":
		if strings.ToLower(t.value) != "attachment" {
			return ErrBadValue
		}
		on := true
		q.HasAttachment = &on
	default:
		return &UnknownKeyError{Key: t.key}
	}
	return nil
}

// keys are the keys the language knows.
var keys = map[string]struct{}{
	"from": {}, "to": {}, "subject": {}, "after": {}, "before": {}, "folder": {}, "account": {}, "is": {}, "has": {},
}

// queryTerms splits a search into its terms: runs of non-space, a key being letters before a
// colon, and a double-quoted run one value or phrase (to the end when it is left open).
func queryTerms(s string) ([]term, error) {
	var terms []term
	rest := s
	for {
		rest = strings.TrimLeftFunc(rest, unicode.IsSpace)
		if rest == "" {
			return terms, nil
		}
		if len(terms) == maxQueryTerms {
			return nil, ErrQueryTooLong
		}
		if negated(rest) {
			return nil, ErrNegation
		}
		var t term
		if colon := strings.IndexByte(rest, ':'); colon > 0 && isKeyName(rest[:colon]) {
			t.key, t.hasKey = rest[:colon], true
			rest = rest[colon+1:]
		}
		t.value, rest = queryValue(rest)
		if !t.hasKey && t.value == "" {
			continue // an empty phrase ("") searches for nothing
		}
		terms = append(terms, t)
	}
}

// negated is whether text starts with a minus meant as "not": one before a letter or a quote.
// A minus before a digit (-5) or alone is a word.
func negated(text string) bool {
	rest, ok := strings.CutPrefix(text, "-")
	if !ok || rest == "" {
		return false
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return r == '"' || unicode.IsLetter(r)
}

// isKeyName is whether a word is a key's name: ASCII letters only.
func isKeyName(word string) bool {
	for i := 0; i < len(word); i++ {
		c := word[i]
		if !(c >= 'a' && c <= 'z') && !(c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return word != ""
}

// queryValue is the value at the start of text, a double-quoted run or a run up to a space, and
// what follows it.
func queryValue(text string) (string, string) {
	if strings.HasPrefix(text, `"`) {
		inner := text[1:]
		if end := strings.IndexByte(inner, '"'); end >= 0 {
			return strings.TrimSpace(inner[:end]), inner[end+1:]
		}
		return strings.TrimSpace(inner), ""
	}
	end := strings.IndexFunc(text, unicode.IsSpace)
	if end < 0 {
		return text, ""
	}
	return text[:end], text[end:]
}
