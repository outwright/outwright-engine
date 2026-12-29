// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/mime"
)

// Reading messages, flags, moving, appending and expunging.

// summaryItems is what a folder list fetches of each message (BODYSTRUCTURE for the calendar
// parts it names), with a sample of its body (sampleBytes) for the preview.
const summaryItems = "UID FLAGS INTERNALDATE RFC822.SIZE BODYSTRUCTURE BODY.PEEK[HEADER] BODY.PEEK[TEXT]<0.4096>"

// summaryItemsFor is summaryItems with the mail's id across folders where the server gives one:
// Gmail's X-GM-MSGID, else RFC 8474's EMAILID.
func (c *Client) summaryItemsFor() string {
	switch {
	case c.has("X-GM-EXT-1"):
		return "(" + summaryItems + " X-GM-MSGID)"
	case c.has("OBJECTID"):
		return "(" + summaryItems + " EMAILID)"
	}
	return "(" + summaryItems + ")"
}

const (
	// sampleBytes is how much of a body summaryItems fetches.
	sampleBytes = 4096
	// previewStart is how much of an HTML part is fetched again when the sample held none of its
	// text: a mail template's head (styles, fonts) often runs past the sample.
	previewStart = 64 << 10
)

// maxMessageIDHits is the most messages a Message-ID search checks one by one: the newest that
// SEARCH finds.
const maxMessageIDHits = 50

// fetchPreviewStarts fetches, for each summary whose preview is an HTML part and whose sample
// held none of its text, the part's start (previewStart bytes, whatever more the server sends
// dropped), one FETCH for each section a chunk of them shares. A server that refuses it leaves
// those summaries as they were.
func (c *Client) fetchPreviewStarts(found map[uint32]MessageSummary) error {
	bySection := map[string][]uint32{}
	for uid, s := range found {
		if s.PreviewPart == nil || len(s.PartialText) < sampleBytes || mime.PreviewFromPartial(s.PartialText, s.Headers, 1) != "" {
			continue
		}
		bySection[s.PreviewPart.Section] = append(bySection[s.PreviewPart.Section], uid)
	}
	sections := slices.Sorted(maps.Keys(bySection))
	for _, section := range sections {
		uids := bySection[section]
		slices.Sort(uids)
		for _, chunk := range chunks(uids, c.timing.fetchChunkSize()) {
			done, err := c.run(word("UID FETCH"), word(uidSetText(chunk)),
				word("(UID BODY.PEEK["+section+"]<0."+strconv.Itoa(previewStart)+">)"))
			var refused *Error
			if errors.As(err, &refused) && (refused.Kind == KindNo || refused.Kind == KindBad || refused.Kind == KindUnavailable) {
				continue // a tagged NO or BAD, whatever its code: the preview stays as the sample made it
			}
			if err != nil {
				return err
			}
			for _, items := range fetched(done.untagged) {
				uid, ok := items.uid()
				s, known := found[uid]
				if !ok || !known || s.PreviewPart == nil || s.PreviewPart.Section != section {
					continue
				}
				if data, ok := items.section("BODY[" + section + "]"); ok {
					part := *s.PreviewPart
					part.Start = data[:min(len(data), previewStart)]
					s.PreviewPart = &part
					found[uid] = s
				}
			}
		}
	}
	return nil
}

// UIDsSince is the UIDs in the selected folder whose internal date is on or after t's day (UTC).
func (c *Client) UIDsSince(ctx context.Context, t time.Time) ([]uint32, error) {
	var uids []uint32
	err := c.perform(ctx, func() (err error) {
		uids, err = c.search(word("SINCE"), word(searchDate(t)))
		return err
	})
	return uids, err
}

// UIDsBetween is the UIDs of the mail that arrived before before's day (and on or after since's,
// when given).
func (c *Client) UIDsBetween(ctx context.Context, since *time.Time, before time.Time) ([]uint32, error) {
	var uids []uint32
	err := c.perform(ctx, func() (err error) {
		keys := []argument{word("BEFORE"), word(searchDate(before))}
		if since != nil {
			keys = append(keys, word("SINCE"), word(searchDate(*since)))
		}
		uids, err = c.search(keys...)
		return err
	})
	return uids, err
}

// Summaries is what a message list needs of each message, without its body, in the order asked;
// a UID the folder does not have is left out.
func (c *Client) Summaries(ctx context.Context, uids []uint32) ([]MessageSummary, error) {
	var out []MessageSummary
	err := c.perform(ctx, func() error {
		found := map[uint32]MessageSummary{}
		for _, chunk := range chunks(uids, c.timing.fetchChunkSize()) {
			done, err := c.run(word("UID FETCH"), word(uidSetText(chunk)), word(c.summaryItemsFor()))
			if err != nil {
				return err
			}
			wanted := uidSetOf(chunk)
			for _, items := range fetched(done.untagged) {
				if s, ok := items.summary(); ok && wanted[s.UID] {
					found[s.UID] = s
				}
			}
		}
		if err := c.fetchPreviewStarts(found); err != nil {
			return err
		}
		seen := map[uint32]bool{}
		for _, uid := range uids {
			if s, ok := found[uid]; ok && !seen[uid] {
				seen[uid] = true
				out = append(out, s)
			}
		}
		return nil
	})
	return out, err
}

// Body is the whole message, without marking it read.
func (c *Client) Body(ctx context.Context, uid uint32) ([]byte, error) {
	var body []byte
	err := c.perform(ctx, func() error {
		done, err := c.run(word("UID FETCH"), word(strconv.FormatUint(uint64(uid), 10)), word("(UID BODY.PEEK[])"))
		if err != nil {
			return err
		}
		for _, items := range fetched(done.untagged) {
			if u, ok := items.uid(); ok && u == uid {
				if b, ok := items.section("BODY[]"); ok {
					body = b
					return nil
				}
				break
			}
		}
		return ErrMessageGone
	})
	return body, err
}

// Size is the message's size in the selected folder as the server gives it (RFC822.SIZE), its
// body not fetched; false when the server gives none. ErrMessageGone when the message is not there.
func (c *Client) Size(ctx context.Context, uid uint32) (int, bool, error) {
	size, given := 0, false
	err := c.perform(ctx, func() error {
		done, err := c.run(word("UID FETCH"), word(strconv.FormatUint(uint64(uid), 10)), word("(UID RFC822.SIZE)"))
		if err != nil {
			return err
		}
		for _, items := range fetched(done.untagged) {
			if u, ok := items.uid(); ok && u == uid {
				if v, ok := items["RFC822.SIZE"]; ok {
					n, isNumber := v.number()
					size, given = int(n), isNumber
				}
				return nil
			}
		}
		return ErrMessageGone
	})
	return size, given, err
}

// Sizes is the RFC822.SIZE of each of uids the server gave one for, by one UID FETCH a set; a
// message it did not answer, or answered without a size, is left out.
func (c *Client) Sizes(ctx context.Context, uids []uint32) (map[uint32]int, error) {
	found := map[uint32]int{}
	err := c.perform(ctx, func() error {
		for _, chunk := range chunks(uids, c.timing.fetchChunkSize()) {
			done, err := c.run(word("UID FETCH"), word(uidSetText(chunk)), word("(UID RFC822.SIZE)"))
			if err != nil {
				return err
			}
			if done.status != statusOK {
				return failure(done)
			}
			wanted := uidSetOf(chunk)
			for _, items := range fetched(done.untagged) {
				uid, ok := items.uid()
				if !ok || !wanted[uid] {
					continue
				}
				if v, ok := items["RFC822.SIZE"]; ok {
					if n, isNumber := v.number(); isNumber {
						found[uid] = int(n)
					}
				}
			}
		}
		return nil
	})
	return found, err
}

// BodyRange is count bytes of the whole message from offset (BODY.PEEK[]<offset.count>, RFC 3501
// › 6.4.5): fewer at its end, none past it. A server that answers the whole message instead (no
// origin) is the whole, true, for a range from the start, and ErrRangeRefused for any other; one
// that answers a range from another origin than asked is ErrRangeRefused, and NIL for it
// ErrRangeNil (some servers' answer past the end). ErrMessageGone when the message is not there.
func (c *Client) BodyRange(ctx context.Context, uid uint32, offset, count int) ([]byte, bool, error) {
	offset, count = max(0, offset), max(0, count)
	var part []byte
	whole := false
	err := c.perform(ctx, func() error {
		item := "(UID BODY.PEEK[]<" + strconv.Itoa(offset) + "." + strconv.Itoa(count) + ">)"
		done, err := c.run(word("UID FETCH"), word(strconv.FormatUint(uint64(uid), 10)), word(item))
		if err != nil {
			return err
		}
		for _, items := range fetched(done.untagged) {
			if u, ok := items.uid(); !ok || u != uid {
				continue
			}
			if v, ok := items["BODY[]<"+strconv.Itoa(offset)+">"]; ok {
				b, isData := v.data()
				if !isData {
					return ErrRangeNil
				}
				part = b
				return nil
			}
			if v, ok := items["BODY[]"]; ok && offset == 0 {
				b, isData := v.data()
				if !isData {
					return ErrRangeRefused
				}
				part, whole = b, true
				return nil
			}
			if _, ok := items.section("BODY[]"); ok {
				return ErrRangeRefused
			}
			break
		}
		return ErrMessageGone
	})
	return part, whole, err
}

// UIDsWithKeyword is the selected folder's messages with the keyword (RFC 9051 §6.4.4, KEYWORD);
// a keyword that is not an atom finds none.
func (c *Client) UIDsWithKeyword(ctx context.Context, keyword string) ([]uint32, error) {
	if !isKeywordAtom(keyword) {
		return nil, nil
	}
	var uids []uint32
	err := c.perform(ctx, func() error {
		var err error
		uids, err = c.search(word("KEYWORD"), word(keyword))
		return err
	})
	return uids, err
}

// isKeywordAtom is whether s is a keyword as an atom carries it: printable ASCII with none of
// atom-specials (RFC 9051 §9) nor a backslash, at most 64 octets.
func isKeywordAtom(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= ' ' || c >= 0x7f || strings.IndexByte(`(){%*"\]`, c) >= 0 {
			return false
		}
	}
	return true
}

// UIDsWithMessageID is the UIDs in the selected folder whose Message-ID is id (with or without
// its angle brackets). SEARCH HEADER matches a substring, so each hit's own header is checked
// too, in the same turn on the connection; of more than maxMessageIDHits hits only the newest
// count.
func (c *Client) UIDsWithMessageID(ctx context.Context, id string) ([]uint32, error) {
	id = bareID(lineconn.Clean(id))
	if id == "" {
		return nil, nil
	}
	var uids []uint32
	err := c.perform(ctx, func() error {
		var keys []argument
		if !isASCII(id) {
			keys = append(keys, word("CHARSET UTF-8"))
		}
		hits, err := c.search(append(keys, word("HEADER"), str("Message-ID"), str(id))...)
		if err != nil || len(hits) == 0 {
			return err
		}
		checked := hits[max(0, len(hits)-maxMessageIDHits):]
		done, err := c.run(word("UID FETCH"), word(uidSetText(checked)), word("(UID BODY.PEEK[HEADER])"))
		if err != nil {
			return err
		}
		wanted := uidSetOf(checked)
		matching := map[uint32]bool{}
		for _, items := range fetched(done.untagged) {
			uid, ok := items.uid()
			header, has := items.section("BODY[HEADER]")
			if !ok || !has || !wanted[uid] {
				continue
			}
			if m, err := mime.ParseHeaders(header, mime.DefaultLimits()); err == nil && strings.EqualFold(bareID(m.MessageID), id) {
				matching[uid] = true
			}
		}
		uids = sortedUIDs(matching)
		return nil
	})
	return uids, err
}

// EmailIDs is each message's id across folders in the selected folder, as summaries give it
// (Gmail's X-GM-MSGID, else RFC 8474's EMAILID); empty when the server gives neither.
func (c *Client) EmailIDs(ctx context.Context, uids []uint32) (map[uint32]string, error) {
	item := ""
	switch {
	case c.has("X-GM-EXT-1"):
		item = "X-GM-MSGID"
	case c.has("OBJECTID"):
		item = "EMAILID"
	}
	out := map[uint32]string{}
	if item == "" || len(uids) == 0 {
		return out, nil
	}
	err := c.perform(ctx, func() error {
		for _, chunk := range chunks(uids, c.timing.fetchChunkSize()) {
			done, err := c.run(word("UID FETCH"), word(uidSetText(chunk)), word("(UID "+item+")"))
			if err != nil {
				return err
			}
			wanted := uidSetOf(chunk)
			for _, items := range fetched(done.untagged) {
				if uid, ok := items.uid(); ok && wanted[uid] {
					if id := items.emailID(); id != "" {
						out[uid] = id
					}
				}
			}
		}
		return nil
	})
	return out, err
}

// bareID is a Message-ID without its angle brackets and surrounding white space.
func bareID(text string) string { return strings.Trim(text, "<> \t") }

// SetFlags adds the flags to the messages, or takes them away; anything that is not a flag is
// left out.
func (c *Client) SetFlags(ctx context.Context, flags []string, uids []uint32, add bool) error {
	return c.perform(ctx, func() error {
		valid := validFlags(flags)
		if len(valid) == 0 {
			return nil
		}
		change := "-FLAGS.SILENT"
		if add {
			change = "+FLAGS.SILENT"
		}
		for _, chunk := range chunks(uids, c.timing.storeChunkSize()) {
			if _, err := c.run(word("UID STORE"), word(uidSetText(chunk)), word(change), word("("+strings.Join(valid, " ")+")")); err != nil {
				return err
			}
		}
		return nil
	})
}

// Flags is the flags of messages in the selected folder, by UID; a UID the server has no more is
// absent.
func (c *Client) Flags(ctx context.Context, uids []uint32) (map[uint32][]string, error) {
	found := map[uint32][]string{}
	err := c.perform(ctx, func() error {
		for _, chunk := range chunks(uids, c.timing.storeChunkSize()) {
			done, err := c.run(word("UID FETCH"), word(uidSetText(chunk)), word("(UID FLAGS)"))
			if err != nil {
				return err
			}
			wanted := uidSetOf(chunk)
			for _, items := range fetched(done.untagged) {
				uid, ok := items.uid()
				flags, has := items.flags()
				if ok && has && wanted[uid] {
					found[uid] = flags
				}
			}
		}
		return nil
	})
	return found, err
}

// Move moves messages with MOVE when the server offers it, else with COPY, \Deleted and UID
// EXPUNGE (only with UIDPLUS: a plain EXPUNGE could remove other messages, so without it the
// originals are left marked \Deleted). It returns the new UID of each moved message as COPYUID
// tells it; empty when the server does not. The UIDs go in sets short enough for one line.
func (c *Client) Move(ctx context.Context, uids []uint32, path string) (map[uint32]uint32, error) {
	moved := map[uint32]uint32{}
	err := c.perform(ctx, func() error {
		for _, chunk := range chunks(uids, c.timing.storeChunkSize()) {
			set := uidSetText(chunk)
			verb := "UID COPY"
			if c.has("MOVE") {
				verb = "UID MOVE"
			}
			done, err := c.execute(word(verb), word(set), mailbox(path))
			if err != nil {
				return err
			}
			if err := check(done, path); err != nil {
				return err
			}
			for from, to := range copiedUIDs(done) {
				moved[from] = to
			}
			if verb == "UID MOVE" {
				continue
			}
			if _, err := c.run(word("UID STORE"), word(set), word(`+FLAGS.SILENT (\Deleted)`)); err != nil {
				return err
			}
			if c.has("UIDPLUS") {
				if _, err := c.run(word("UID EXPUNGE"), word(set)); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return moved, err
}

// Append stores a message in a folder; its UID when the server says (APPENDUID).
func (c *Client) Append(ctx context.Context, msg []byte, path string, flags []string) (uint32, bool, error) {
	var uid uint32
	var known bool
	err := c.perform(ctx, func() error {
		if len(msg) > maxLiteral {
			return &Error{Kind: KindNo, Text: "The message is larger than 64 MiB"}
		}
		args := []argument{word("APPEND"), mailbox(path)}
		if valid := validFlags(flags); len(valid) > 0 {
			args = append(args, word("("+strings.Join(valid, " ")+")"))
		}
		done, err := c.execute(append(args, literal(msg))...)
		if err != nil {
			return err
		}
		if err := check(done, path); err != nil {
			return err
		}
		parts := words(done.code)
		if !done.hasCode || len(parts) != 3 || upper(parts[0]) != "APPENDUID" {
			return nil
		}
		if n, ok := decimal(parts[2], 10); ok && n <= 0xffff_ffff {
			uid, known = uint32(n), true
		}
		return nil
	})
	return uid, known, err
}

// TrashGmail puts messages of the selected folder in Gmail's Trash by its label (UID STORE
// +X-GM-LABELS (\Trash), Gmail's IMAP extensions), whether or not the Trash is shown to IMAP:
// Gmail takes them out of every other label and deletes them for good after 30 days. Only on a
// server offering X-GM-EXT-1.
func (c *Client) TrashGmail(ctx context.Context, uids []uint32) error {
	return c.perform(ctx, func() error {
		if !c.has("X-GM-EXT-1") {
			return &Error{Kind: KindExtensionMissing}
		}
		for _, chunk := range chunks(uids, c.timing.storeChunkSize()) {
			if _, err := c.run(word("UID STORE"), word(uidSetText(chunk)), word("+X-GM-LABELS"), word(`(\Trash)`)); err != nil {
				return err
			}
		}
		return nil
	})
}

// Expunge removes the named messages of the selected folder that are marked \Deleted, and no
// others. It needs UIDPLUS.
func (c *Client) Expunge(ctx context.Context, uids []uint32) error {
	return c.perform(ctx, func() error {
		if !c.has("UIDPLUS") {
			return &Error{Kind: KindExtensionMissing}
		}
		for _, chunk := range chunks(uids, c.timing.storeChunkSize()) {
			if _, err := c.run(word("UID EXPUNGE"), word(uidSetText(chunk))); err != nil {
				return err
			}
		}
		return nil
	})
}

// ExpungeAlone removes the messages with these UIDs from the selected folder, already marked
// \Deleted: by UID EXPUNGE with UIDPLUS, else by EXPUNGE while no other message there is marked
// \Deleted. False, with nothing removed, when another is: EXPUNGE would take it too.
func (c *Client) ExpungeAlone(ctx context.Context, uids []uint32) (bool, error) {
	if len(uids) == 0 {
		return true, nil
	}
	if c.has("UIDPLUS") {
		return true, c.Expunge(ctx, uids)
	}
	alone := false
	err := c.perform(ctx, func() error {
		deleted, err := c.search(word("DELETED"))
		if err != nil {
			return err
		}
		for _, uid := range deleted {
			if !slices.Contains(uids, uid) {
				return nil
			}
		}
		if _, err := c.run(word("EXPUNGE")); err != nil {
			return err
		}
		alone = true
		return nil
	})
	return alone, err
}

// copiedUIDs is old UID to new from the COPYUID codes of a COPY or MOVE (RFC 4315 section 3).
func copiedUIDs(done *completion) map[uint32]uint32 {
	var codes []string
	for _, r := range done.untagged {
		if r.kind == respStatus && r.tag == "" && r.status == statusOK && r.hasCode {
			codes = append(codes, r.code)
		}
	}
	if done.hasCode {
		codes = append(codes, done.code)
	}
	mapping := map[uint32]uint32{}
	for _, code := range codes {
		parts := words(code)
		if len(parts) != 4 || upper(parts[0]) != "COPYUID" {
			continue
		}
		sources, ok1 := uidSet(parts[2])
		targets, ok2 := uidSet(parts[3])
		if !ok1 || !ok2 || len(sources) != len(targets) {
			continue
		}
		for i, source := range sources {
			mapping[source] = targets[i]
		}
	}
	return mapping
}

// maxUIDSet is the most UIDs a set from the server may name.
const maxUIDSet = 10_000

// uidSet is the UIDs of a set such as `4:6,9`, in order; false when it is malformed or names more
// than maxUIDSet.
func uidSet(text string) ([]uint32, bool) {
	var out []uint32
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' }) {
		ends := strings.Split(part, ":")
		if len(ends) > 2 {
			return nil, false
		}
		var numbers []uint32
		for _, e := range ends {
			n, ok := decimal(e, 10)
			if !ok || n > 0xffff_ffff {
				return nil, false
			}
			numbers = append(numbers, uint32(n))
		}
		lo, hi := min(numbers[0], numbers[len(numbers)-1]), max(numbers[0], numbers[len(numbers)-1])
		if int(hi-lo) >= maxUIDSet-len(out) {
			return nil, false
		}
		for n := lo; ; n++ {
			out = append(out, n)
			if n == hi {
				break
			}
		}
	}
	return out, true
}

func uidSetOf(uids []uint32) map[uint32]bool {
	set := make(map[uint32]bool, len(uids))
	for _, u := range uids {
		set[u] = true
	}
	return set
}
