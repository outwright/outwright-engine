// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// NOTIFY (RFC 5465), COMPRESS=DEFLATE (RFC 4978), ESEARCH (RFC 4731) and BINARY (RFC 3516). Each is
// used only where the server offers it; without it every command is what it always was.

// MARK: NOTIFY

// maxNotifyFolders bounds the folders one NOTIFY names (a watch set is a handful).
const maxNotifyFolders = 256

// maxNotifyPath bounds a folder's wire path in a NOTIFY.
const maxNotifyPath = 1000

// NotifiedStatus is what the server told of a folder NOTIFY watches (a STATUS response): each
// count only when told.
type NotifiedStatus struct {
	Messages, UIDNext, UIDValidity          uint32
	HasMessages, HasUIDNext, HasUIDValidity bool
}

// merge is s with what later tells.
func (s NotifiedStatus) merge(later NotifiedStatus) NotifiedStatus {
	if later.HasMessages {
		s.Messages, s.HasMessages = later.Messages, true
	}
	if later.HasUIDNext {
		s.UIDNext, s.HasUIDNext = later.UIDNext, true
	}
	if later.HasUIDValidity {
		s.UIDValidity, s.HasUIDValidity = later.UIDValidity, true
	}
	return s
}

// Notifiable is whether a wire path can be named in a NOTIFY: printable 7-bit text (a quoted
// string), as a folder's wire path is (modified UTF-7).
func Notifiable(path string) bool {
	if path == "" || len(path) > maxNotifyPath {
		return false
	}
	for i := 0; i < len(path); i++ {
		if path[i] < 0x20 || path[i] > 0x7e {
			return false
		}
	}
	return true
}

// Notify asks the server (NOTIFY SET STATUS, RFC 5465) to tell this connection, besides the
// selected folder's own changes as IDLE has them, of new mail and expunges in folders (wire
// paths), and each one's status at once; Notified gives what it told, and an IDLE ends when it
// tells. No folders is NOTIFY NONE. KindNo, nothing sent, when the server does not offer NOTIFY; a
// path Notifiable refuses is never sent.
func (c *Client) Notify(ctx context.Context, folders []string) error {
	if len(folders) > maxNotifyFolders || slices.ContainsFunc(folders, func(p string) bool { return !Notifiable(p) }) {
		return ErrProtocolViolation
	}
	return c.perform(ctx, func() error {
		if !c.has("NOTIFY") {
			return &Error{Kind: KindNo, Text: "The server does not offer NOTIFY"}
		}
		if len(folders) == 0 {
			if _, err := c.run(word("NOTIFY NONE")); err != nil {
				return err
			}
			c.setNotifying(nil)
			return nil
		}
		watched := map[string]bool{}
		names := make([]string, 0, len(folders))
		for _, f := range folders {
			if !watched[f] {
				watched[f] = true
				names = append(names, quoted(f))
			}
		}
		// Set first: the STATUS answers come within the command.
		c.setNotifying(watched)
		_, err := c.run(word("NOTIFY SET STATUS (SELECTED (MessageNew MessageExpunge FlagChange)) (MAILBOXES (" +
			strings.Join(names, " ") + ") (MessageNew MessageExpunge))"))
		if err != nil {
			c.setNotifying(nil)
		}
		return err
	})
}

// setNotifying sets the folders NOTIFY watches, forgetting what was told of others.
func (c *Client) setNotifying(watched map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.notifying = watched
	for path := range c.told {
		if !watched[path] {
			delete(c.told, path)
		}
	}
}

// Notified is what the server told of the folders NOTIFY watches since it was last asked, by wire
// path; each told once.
func (c *Client) Notified() map[string]NotifiedStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.told
	c.told = nil
	return out
}

// isNotification is whether r tells of a folder NOTIFY watches.
func (c *Client) isNotification(r response) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.notifying) == 0 {
		return false
	}
	_, _, ok := notificationOf(r, c.notifying)
	return ok
}

// noteNotification keeps what r tells of a folder NOTIFY watches.
func (c *Client) noteNotification(r response) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.notifying) == 0 {
		return
	}
	path, st, ok := notificationOf(r, c.notifying)
	if !ok {
		return
	}
	if c.told == nil {
		c.told = map[string]NotifiedStatus{}
	}
	c.told[path] = c.told[path].merge(st)
}

// notificationOf is a STATUS response's folder and counts (RFC 3501 §7.2.4), when the folder is
// one watched; false for anything else.
func notificationOf(r response, watched map[string]bool) (string, NotifiedStatus, bool) {
	if r.kind != respData || r.hasNumber || r.keyword != "STATUS" || len(r.values) != 2 || r.values[1].kind != kindList {
		return "", NotifiedStatus{}, false
	}
	name, ok := r.values[0].text()
	if !ok {
		return "", NotifiedStatus{}, false
	}
	if strings.EqualFold(name, "INBOX") {
		for w := range watched {
			if strings.EqualFold(w, "INBOX") {
				name = w
			}
		}
	}
	if !watched[name] {
		return "", NotifiedStatus{}, false
	}
	var st NotifiedStatus
	items := r.values[1].list
	for i := 0; i+1 < len(items); i += 2 {
		item, ok := items[i].text()
		if !ok {
			continue
		}
		n, ok := items[i+1].number()
		if !ok {
			continue
		}
		switch upper(item) {
		case "MESSAGES":
			st.Messages, st.HasMessages = n, true
		case "UIDNEXT":
			st.UIDNext, st.HasUIDNext = n, true
		case "UIDVALIDITY":
			st.UIDValidity, st.HasUIDValidity = n, true
		}
	}
	return name, st, true
}

// MARK: COMPRESS=DEFLATE

// Compress compresses the connection both ways (COMPRESS DEFLATE, RFC 4978) from here on; once
// compressed it does nothing. KindNo, nothing sent, when the server does not offer it; a NO from
// the server (compression on already) leaves the connection as it was. Reads keep their limits and
// timeouts, on the inflated bytes.
func (c *Client) Compress(ctx context.Context) error {
	return c.perform(ctx, func() error {
		if !c.has("COMPRESS=DEFLATE") {
			return &Error{Kind: KindNo, Text: "The server does not offer COMPRESS=DEFLATE"}
		}
		if c.compressed {
			return nil
		}
		if _, err := c.run(word("COMPRESS DEFLATE")); err != nil {
			return err
		}
		if err := c.conn.Compress(); err != nil {
			return netError(err)
		}
		c.compressed = true
		return nil
	})
}

// MARK: ESEARCH

// maxESearchUIDs bounds the UIDs one ESEARCH answer's ranges may name: a range of every UID
// there is would be four billion.
const maxESearchUIDs = 1 << 22

// esearch runs UID SEARCH RETURN (ALL) with keys (RFC 4731): the UIDs its ESEARCH answer's ranges
// name, sorted, each once.
func (c *Client) esearch(keys ...argument) ([]uint32, error) {
	done, err := c.run(append([]argument{word("UID SEARCH RETURN (ALL)")}, keys...)...)
	if err != nil {
		return nil, err
	}
	tag := c.currentTag()
	var found []uint32
	for _, r := range done.untagged {
		uids, ours, err := esearchOf(r, tag)
		if err != nil {
			return nil, err
		}
		if !ours {
			continue
		}
		if len(found)+len(uids) > maxESearchUIDs {
			return nil, ErrProtocolViolation
		}
		found = append(found, uids...)
	}
	slices.Sort(found)
	return slices.Compact(found), nil
}

// currentTag is the tag of the command sent last.
func (c *Client) currentTag() string { return fmt.Sprintf("A%04d", c.tagNumber) }

// esearchOf is the UIDs (sorted, each once) an ESEARCH response's ALL names, when it answers the
// command tagged tag (a response without a tag answers the command under way); ours false for any
// other response. A range that is not numbers, or names more than maxESearchUIDs, is a protocol
// violation.
func esearchOf(r response, tag string) (uids []uint32, ours bool, err error) {
	if r.kind != respData || r.hasNumber || r.keyword != "ESEARCH" {
		return nil, false, nil
	}
	values := r.values
	if len(values) > 0 && values[0].kind == kindList {
		correlator := values[0].list
		if len(correlator) != 2 {
			return nil, false, nil
		}
		name, _ := correlator[0].text()
		value, _ := correlator[1].text()
		if upper(name) != "TAG" || value != tag {
			return nil, false, nil
		}
		values = values[1:]
	}
	if len(values) > 0 && values[0].kind == kindAtom && upper(values[0].atom) == "UID" {
		values = values[1:]
	}
	for i := 0; i+1 < len(values); i += 2 {
		name, ok := values[i].text()
		if !ok || upper(name) != "ALL" {
			continue
		}
		if values[i+1].kind != kindAtom {
			return nil, true, ErrProtocolViolation
		}
		got, err := expandSet(values[i+1].atom, maxESearchUIDs-len(uids))
		if err != nil {
			return nil, true, err
		}
		uids = append(uids, got...)
	}
	slices.Sort(uids)
	return slices.Compact(uids), true, nil
}

// expandSet is the numbers a sequence set of numbers (`1:3,7`, either end of a range first) names,
// at most limit of them; `*`, 0 or anything not a number is a protocol violation.
func expandSet(set string, limit int) ([]uint32, error) {
	var out []uint32
	for part := range strings.SplitSeq(set, ",") {
		from, to, isRange := strings.Cut(part, ":")
		if !isRange {
			to = from
		}
		a, okA := decimal(from, 10)
		b, okB := decimal(to, 10)
		if !okA || !okB || a == 0 || b == 0 || a > 0xffff_ffff || b > 0xffff_ffff {
			return nil, ErrProtocolViolation
		}
		lo, hi := min(a, b), max(a, b)
		if left := limit - len(out); left <= 0 || hi-lo >= uint64(left) {
			return nil, ErrProtocolViolation
		}
		for n := lo; n <= hi; n++ {
			out = append(out, uint32(n))
		}
	}
	return out, nil
}

// MARK: BINARY

// SectionPart is one section of a message as Parts fetched it: the bytes, and whether the server
// decoded them (BINARY) rather than sending them as the message has them.
type SectionPart struct {
	Data    []byte
	Decoded bool
}

// errUnknownCTE is the code of a BINARY the server cannot decode (RFC 3516 §4.3).
const errUnknownCTE = "UNKNOWN-CTE"

// Parts is parts of the message by their sections (BODY.PEEK[<section>], a part's MIME header
// as <section>.MIME) in one UID FETCH, without marking it read, each part's body decoded by the
// server where it offers BINARY (BINARY.PEEK[<section>], RFC 3516) and marked so; a MIME header,
// and every section from a server without BINARY or one that cannot decode a part's encoding
// (NO [UNKNOWN-CTE]), as the message has it.
func (c *Client) Parts(ctx context.Context, uid uint32, sections []string) (map[string]SectionPart, error) {
	return c.partsUpTo(ctx, uid, sections, -1)
}

// PartsUpTo is Parts with each part's body fetched no further than its first n bytes
// (BODY.PEEK[<section>]<0.n>, BINARY.PEEK[<section>]<0.n>): a server that keeps to the range asked
// sends no more of a longer part, whatever size its BODYSTRUCTURE tells. A MIME header is fetched
// whole.
func (c *Client) PartsUpTo(ctx context.Context, uid uint32, sections []string, n int) (map[string]SectionPart, error) {
	return c.partsUpTo(ctx, uid, sections, max(n, 0))
}

// partsUpTo is Parts, each part's body no further than upTo bytes when upTo is not negative.
func (c *Client) partsUpTo(ctx context.Context, uid uint32, sections []string, upTo int) (map[string]SectionPart, error) {
	binary := c.has("BINARY")
	got, err := c.sections(ctx, uid, sections, binary, upTo)
	var e *Error
	if binary && errors.As(err, &e) && e.Kind == KindNo && e.Code == errUnknownCTE {
		return c.sections(ctx, uid, sections, false, upTo)
	}
	return got, err
}

// sections fetches sections of the message in one UID FETCH, each part's body by BINARY when
// binary, and no further than upTo bytes when upTo is not negative; ErrMessageGone when the server
// answered none.
func (c *Client) sections(ctx context.Context, uid uint32, sections []string, binary bool, upTo int) (map[string]SectionPart, error) {
	if len(sections) == 0 || len(sections) > maxSections || !allValid(sections) {
		return nil, ErrProtocolViolation
	}
	byBinary := func(s string) bool { return binary && !strings.HasSuffix(s, mimeSuffix) }
	items := make([]string, 0, len(sections)+1)
	items = append(items, "UID")
	for _, s := range sections {
		partial := ""
		if upTo >= 0 && !strings.HasSuffix(s, mimeSuffix) {
			partial = "<0." + strconv.Itoa(upTo) + ">"
		}
		if byBinary(s) {
			items = append(items, "BINARY.PEEK["+s+"]"+partial)
		} else {
			items = append(items, "BODY.PEEK["+s+"]"+partial)
		}
	}
	out := map[string]SectionPart{}
	err := c.perform(ctx, func() error {
		done, err := c.execute(word("UID FETCH"), word(strconv.FormatUint(uint64(uid), 10)), word("("+strings.Join(items, " ")+")"))
		if err != nil {
			return err
		}
		if done.status != statusOK {
			if ws := words(done.code); done.status == statusNo && done.hasCode && len(ws) > 0 && upper(ws[0]) == errUnknownCTE {
				return &Error{Kind: KindNo, Text: done.text, Code: errUnknownCTE}
			}
			return failure(done)
		}
		for _, f := range fetched(done.untagged) {
			if u, ok := f.uid(); !ok || u != uid {
				continue
			}
			for _, s := range sections {
				name := "BODY[" + s + "]"
				if byBinary(s) {
					name = "BINARY[" + s + "]"
				}
				if b, ok := f.exactSection(name); ok && b != nil {
					out[s] = SectionPart{Data: b, Decoded: byBinary(s)}
				}
			}
			break
		}
		if len(out) == 0 {
			return ErrMessageGone
		}
		return nil
	})
	return out, err
}
