// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
)

// FetchBodies fetches the whole messages of uids in the selected folder, without marking them
// read, by sets (one UID FETCH … BODY.PEEK[] per fetchChunk of them), and hands each to each as
// its answer arrives, in the server's order: nothing waits for the whole set. A message not on the
// server is not handed over. An error from each stops the handing over and is returned once the
// server has ended the command, so the connection stays in step and serves the next one. Its
// answer is bounded as a message's literals are (maxLiteral each); FetchBodiesWithin bounds it by
// the sizes asked for.
func (c *Client) FetchBodies(ctx context.Context, uids []uint32, each func(uid uint32, raw []byte) error) error {
	return c.fetchBodies(ctx, uids, 0, each)
}

// bodySlack is what a set's answer may take beyond its messages' sizes: each FETCH's own words,
// and what the server tells meanwhile (EXISTS, a flag changed).
const (
	bodySlack       = 1 << 10
	bodySlackPerSet = 64 << 10
)

// drainBytes is the most of a set left to come that is read to keep the connection after the
// caller stopped: about a second or two on a slow network, what a new connection costs. Past it the
// connection is let go.
const drainBytes = 256 << 10

// FetchBodiesWithin is FetchBodies of messages whose sizes come to within bytes (the server's
// RFC822.SIZE, or a cap where none is known): an answer past it (and bodySlack a message) is a
// protocol violation. When each stops it, what is left of the set is not downloaded: past
// drainBytes the connection is let go at once (Broken), as nothing else stops a FETCH the server
// is streaming.
func (c *Client) FetchBodiesWithin(ctx context.Context, uids []uint32, within int, each func(uid uint32, raw []byte) error) error {
	if within <= 0 {
		within = 1
	}
	return c.fetchBodies(ctx, uids, within, each)
}

// fetchBodies is FetchBodies, within bytes of messages when above zero.
func (c *Client) fetchBodies(ctx context.Context, uids []uint32, within int, each func(uid uint32, raw []byte) error) error {
	var stopped error
	limit := saturatingAdd(saturatingAdd(within, saturatingMul(len(uids), bodySlack)), c.timing.setSlackBytes())
	if within <= 0 {
		limit = saturatingMul(len(uids), maxLiteral+bodySlack)
	}
	read := 0
	err := c.perform(ctx, func() error {
		for _, chunk := range chunks(uids, c.timing.fetchChunkSize()) {
			wanted := uidSetOf(chunk)
			done, err := c.executeEach(func(r response, n int) bool {
				read = saturatingAdd(read, n)
				uid, raw, ok := bodyOf(r)
				if ok && wanted[uid] && stopped == nil {
					delete(wanted, uid)
					stopped = each(uid, raw)
				}
				// Stopped with much of the set still to come: the connection goes, the rest unread.
				return stopped != nil && within > 0 && limit-read > c.timing.drainBytes()
			}, streamLimit{bytes: limit - read, answers: answersFor(len(chunk))}, word("UID FETCH"), word(uidSetText(chunk)), word("(UID BODY.PEEK[])"))
			if errors.Is(err, errCut) {
				return nil
			}
			if err != nil {
				return err
			}
			if done.status != statusOK {
				return failure(done)
			}
			if stopped != nil {
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return stopped
}

// answersFor bounds the untagged answers to a FETCH of n messages: a few for each, and what the
// server tells meanwhile.
func answersFor(n int) int { return saturatingAdd(saturatingMul(n, 4), 64) }

// saturatingMul is a*b for counts that are not negative, at most the largest int.
func saturatingMul(a, b int) int {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > math.MaxInt/b {
		return math.MaxInt
	}
	return a * b
}

// bodyOf is a FETCH answer's uid and whole message; false for any other answer, or one without
// either.
func bodyOf(r response) (uint32, []byte, bool) {
	if r.kind != respData || !r.hasNumber || r.keyword != "FETCH" {
		return 0, nil, false
	}
	items := fetchItems(r.values)
	uid, ok := items.uid()
	if !ok || uid == 0 {
		return 0, nil, false
	}
	raw, ok := items.section("BODY[]")
	if !ok || raw == nil {
		return 0, nil, false
	}
	return uid, raw, true
}

// maxSection is the longest section asked for.
const maxSection = 64

// validSection is a part's section as RFC 9051 §6.4.5 numbers it: numbers from 1 joined by dots.
func validSection(section string) bool {
	if section == "" || len(section) > maxSection || section[0] == '.' || section[len(section)-1] == '.' {
		return false
	}
	for i := 0; i < len(section); i++ {
		ch := section[i]
		if ch == '.' && section[i-1] == '.' || ch != '.' && (ch < '0' || ch > '9') {
			return false
		}
	}
	return true
}

// maxSections bounds the sections one Parts asks for.
const maxSections = 32

// mimeSuffix names a part's MIME header (RFC 9051 §6.4.5: the part's section and ".MIME").
const mimeSuffix = ".MIME"

// validPartSection is a section Parts asks for: a part's number, or its MIME header.
func validPartSection(section string) bool {
	return validSection(strings.TrimSuffix(section, mimeSuffix))
}

func allValid(sections []string) bool {
	for _, s := range sections {
		if !validPartSection(s) {
			return false
		}
	}
	return true
}

// Structure is the message's single parts as its BODYSTRUCTURE gives them, by section;
// ErrMessageGone when the server answered none for it.
func (c *Client) Structure(ctx context.Context, uid uint32) ([]StructurePart, error) {
	var parts []StructurePart
	err := c.perform(ctx, func() error {
		done, err := c.run(word("UID FETCH"), word(strconv.FormatUint(uint64(uid), 10)), word("(UID BODYSTRUCTURE)"))
		if err != nil {
			return err
		}
		for _, f := range fetched(done.untagged) {
			if u, ok := f.uid(); !ok || u != uid {
				continue
			}
			if v, ok := f["BODYSTRUCTURE"]; ok && v.kind == kindList && len(v.list) > 0 {
				parts = structureOf(v)
				return nil
			}
			break
		}
		return ErrMessageGone
	})
	return parts, err
}
