// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
)

// Fetching ahead by sets: one UID FETCH for many bodies, cut by time, giving way to the owner,
// keeping what came before a cut, and never decrypting.

// bodySets is the uids of each FETCH of whole bodies the server served, in order.
func bodySets(served []string) [][]uint32 {
	var out [][]uint32
	for _, line := range served {
		if !strings.Contains(line, "UID FETCH") || !strings.Contains(line, "BODY.PEEK[])") {
			continue
		}
		words := strings.Fields(line)
		i := slices.Index(words, "FETCH")
		if i < 0 || i+1 >= len(words) {
			continue
		}
		out = append(out, uidsIn(words[i+1]))
	}
	return out
}

// uidsIn is the uids of an IMAP uid set ("1:3,7").
func uidsIn(set string) []uint32 {
	var out []uint32
	for _, part := range strings.Split(set, ",") {
		from, to, ranged := strings.Cut(part, ":")
		a, err := strconv.ParseUint(from, 10, 32)
		if err != nil {
			continue
		}
		b := a
		if ranged {
			if b, err = strconv.ParseUint(to, 10, 32); err != nil {
				continue
			}
		}
		for u := a; u <= b && u-a < 10_000; u++ {
			out = append(out, uint32(u))
		}
	}
	return out
}

func countServed(served []string, word string) int {
	n := 0
	for _, line := range served {
		if strings.Contains(line, word) {
			n++
		}
	}
	return n
}

// deliverMany delivers n messages of about size bytes to the Inbox, the newest last.
func (h *harness) deliverMany(n, size int) {
	h.t.Helper()
	for i := range n {
		h.imap.Deliver(msg{subject: "m" + strconv.Itoa(i), date: daysAgo(float64(n-i) / 10),
			body: strings.Repeat("x", size)}.bytes(), "INBOX")
	}
}

func (h *harness) heldCount(folder model.FolderID) int {
	h.t.Helper()
	n := 0
	for _, r := range h.rowsIn(folder) {
		if r.HasBody {
			n++
		}
	}
	return n
}

// networkClock is the clock of a network that carries rate bytes a second: the bytes the server has
// sent so far, over the rate, and the time the test has moved it on by hand (waited).
type networkClock struct {
	imap   *imapserver.Server
	rate   int64
	waited atomic.Int64
}

func (c *networkClock) now() time.Time {
	return time.Unix(0, 0).Add(time.Duration(c.imap.Sent()*int64(time.Second)/c.rate + c.waited.Load()))
}
