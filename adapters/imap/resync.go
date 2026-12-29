// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"
	"fmt"
	"strings"
)

// CONDSTORE and QRESYNC (RFC 7162): asking a folder what changed since a mod-sequence.

// ResyncMode is what this connection enabled of RFC 7162.
func (c *Client) ResyncMode() ResyncMode {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.enabled["QRESYNC"]:
		return ResyncQResync
	case c.enabled["CONDSTORE"]:
		return ResyncCondStore
	}
	return ResyncNone
}

// enableResync turns on QRESYNC, or CONDSTORE alone, when the capabilities offer it: the step
// after any authentication, run inside its turn. What is on is what the server's ENABLED says; a
// NO or BAD leaves nothing on.
func (c *Client) enableResync() error {
	c.mu.Lock()
	c.enabled = map[string]bool{}
	c.mu.Unlock()
	if !c.has("ENABLE") {
		return nil
	}
	wanted := ""
	switch {
	case c.has("QRESYNC"):
		wanted = "QRESYNC"
	case c.has("CONDSTORE"):
		wanted = "CONDSTORE"
	default:
		return nil
	}
	done, err := c.execute(word("ENABLE"), word(wanted))
	if err != nil || done.status != statusOK {
		return err
	}
	enabled := map[string]bool{}
	for _, r := range done.untagged {
		if r.kind != respData || r.hasNumber || r.keyword != "ENABLED" {
			continue
		}
		for _, v := range r.values {
			if t, ok := v.text(); ok {
				enabled[upper(t)] = true
			}
		}
	}
	if enabled["QRESYNC"] {
		enabled["CONDSTORE"] = true
	}
	c.mu.Lock()
	c.enabled = enabled
	c.mu.Unlock()
	return nil
}

// PresentUIDs is which of uids the selected folder still has, asked in sets short enough for one
// line.
func (c *Client) PresentUIDs(ctx context.Context, uids []uint32) (map[uint32]bool, error) {
	present := map[uint32]bool{}
	err := c.perform(ctx, func() error {
		for _, chunk := range chunks(uids, c.timing.storeChunkSize()) {
			asked := uidSetOf(chunk)
			found, err := c.search(word("UID"), word(uidSetText(chunk)))
			if err != nil {
				return err
			}
			for _, u := range found {
				if asked[u] {
					present[u] = true
				}
			}
		}
		return nil
	})
	return present, err
}

// maxVanishedRanges is how many ranges the VANISHED answers of one command may hold together.
const maxVanishedRanges = 10_000

// SelectFrom selects a folder. With QRESYNC on and a point given, the server is asked what
// changed since it: the UIDs expunged and the flags changed, within the point's known UIDs.
// Otherwise a plain SELECT, and nil for the changes: none were asked for.
func (c *Client) SelectFrom(ctx context.Context, path string, from *QResyncPoint) (FolderStatus, *ResyncChanges, error) {
	var status FolderStatus
	var changes *ResyncChanges
	err := c.perform(ctx, func() error {
		args := []argument{word("SELECT"), mailbox(path)}
		asking := from
		if c.ResyncMode() != ResyncQResync {
			asking = nil
		}
		if asking != nil && c.hasSelected {
			left, err := c.unselect()
			if err != nil {
				return err
			}
			if !left {
				asking = nil
			}
		}
		if asking != nil {
			known := ""
			if asking.Known != nil {
				known = fmt.Sprintf(" %d:%d", asking.Known[0], asking.Known[1])
			}
			args = append(args, word(fmt.Sprintf("(QRESYNC (%d %d%s))", asking.UIDValidity, asking.ModSeq, known)))
		}
		// A SELECT that fails leaves no folder selected (RFC 3501 section 6.3.1).
		c.hasSelected = false
		done, err := c.execute(args...)
		if err != nil {
			return err
		}
		if err := check(done, path); err != nil {
			return err
		}
		c.hasSelected = true
		untagged := afterClosed(done.untagged)
		if status, err = folderStatus(untagged); err != nil || asking == nil {
			return err
		}
		found, ok := resyncChanges(untagged)
		if !ok {
			return ErrProtocolViolation
		}
		changes = &found
		return nil
	})
	return status, changes, err
}

// unselect leaves the selected folder without expunging (UNSELECT, RFC 3691; part of IMAP4rev2),
// so the next SELECT's answer has no [CLOSED] to be split by: some servers (Stalwart v0.16) say
// what changed in the folder selected before [CLOSED], where it reads as said of the one left.
// False when the server has no UNSELECT or refuses it, the folder still selected.
func (c *Client) unselect() (bool, error) {
	if !c.has("UNSELECT") && !c.has("IMAP4REV2") {
		return false, nil
	}
	done, err := c.execute(word("UNSELECT"))
	if err != nil || done.status != statusOK {
		return false, err
	}
	c.hasSelected = false
	return true, nil
}

// LeaveSelected leaves the folder the connection has selected, if any (UNSELECT): true once none
// is, false when the server has no UNSELECT or refuses it, the folder still selected (selecting
// another folder leaves it then).
func (c *Client) LeaveSelected(ctx context.Context) (bool, error) {
	var left bool
	err := c.perform(ctx, func() error {
		if !c.hasSelected {
			left = true
			return nil
		}
		var err error
		left, err = c.unselect()
		return err
	})
	return left, err
}

// afterClosed is the responses that speak of the folder just selected: under QRESYNC everything
// before [CLOSED] was about the folder left (RFC 7162 section 3.2.11).
func afterClosed(untagged []response) []response {
	for i := len(untagged) - 1; i >= 0; i-- {
		r := untagged[i]
		if r.kind == respStatus && r.tag == "" && r.status == statusOK && r.hasCode && upper(r.code) == "CLOSED" {
			return untagged[i+1:]
		}
	}
	return untagged
}

// resyncChanges is the VANISHED UIDs and the changed flags among untagged; false when VANISHED is
// malformed or holds more than maxVanishedRanges ranges.
func resyncChanges(untagged []response) (ResyncChanges, bool) {
	changes := ResyncChanges{Flags: map[uint32][]string{}}
	for _, r := range untagged {
		if r.kind != respData || r.hasNumber || r.keyword != "VANISHED" {
			continue
		}
		if len(r.values) == 0 {
			return ResyncChanges{}, false
		}
		set, ok := r.values[len(r.values)-1].text()
		if !ok {
			return ResyncChanges{}, false
		}
		ranges, ok := uidRanges(set, maxVanishedRanges-len(changes.Vanished))
		if !ok {
			return ResyncChanges{}, false
		}
		changes.Vanished = append(changes.Vanished, ranges...)
	}
	for _, items := range fetched(untagged) {
		uid, ok := items.uid()
		flags, has := items.flags()
		if ok && has {
			changes.Flags[uid] = flags
		}
	}
	return changes, true
}

// ChangedFlags is the flags of the messages in the selected folder changed since modSeq
// (CHANGEDSINCE), within the span of UIDs when one is given.
func (c *Client) ChangedFlags(ctx context.Context, since uint64, within *[2]uint32) (map[uint32][]string, error) {
	found := map[uint32][]string{}
	err := c.perform(ctx, func() error {
		set := "1:*"
		if within != nil {
			set = fmt.Sprintf("%d:%d", within[0], within[1])
		}
		done, err := c.run(word("UID FETCH"), word(set), word("(UID FLAGS)"), word(fmt.Sprintf("(CHANGEDSINCE %d)", since)))
		if err != nil {
			return err
		}
		for _, items := range fetched(done.untagged) {
			uid, ok := items.uid()
			flags, has := items.flags()
			if ok && has {
				found[uid] = flags
			}
		}
		return nil
	})
	return found, err
}

// uidRanges is the ranges of a UID set such as `4:6,9`, unexpanded, each low to high; false when
// it is malformed (a zero, a `*`, an empty part) or has more than maxRanges parts.
func uidRanges(text string, maxRanges int) ([][2]uint32, bool) {
	var out [][2]uint32
	for _, part := range strings.Split(text, ",") {
		if len(out) >= maxRanges {
			return nil, false
		}
		ends := strings.Split(part, ":")
		if len(ends) > 2 {
			return nil, false
		}
		var numbers []uint32
		for _, e := range ends {
			n, ok := decimal(e, 10)
			if !ok || n == 0 || n > 0xffff_ffff {
				return nil, false
			}
			numbers = append(numbers, uint32(n))
		}
		first, last := numbers[0], numbers[len(numbers)-1]
		out = append(out, [2]uint32{min(first, last), max(first, last)})
	}
	return out, true
}
