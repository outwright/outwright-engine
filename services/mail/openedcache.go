// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"slices"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// The messages read whole kept for the reads that follow (a file saved after the message was
// opened, then the next): opening one may decrypt and parse many megabytes.
const (
	// openedKept is how many messages read whole are kept.
	openedKept = 4
	// openedBytes bounds the bytes they are kept with, their bodies and what was read of them; a
	// message larger alone is not kept.
	openedBytes = 64 << 20
	// openedFor is how long one is kept: what opening it found (a signature's standing) may change.
	openedFor = time.Minute
)

// openedEntry is one message read whole: its body as held, and what reading it found.
type openedEntry struct {
	id      model.MessageID
	account model.AccountID
	raw     []byte
	read    wholeRead
	size    int
	at      time.Time
	// learned is the protections' count of messages that taught them a key when it was opened.
	learned uint64
}

// openedCache keeps the last messages read whole, newest last, by their id and body: a body
// changed since (fetched again, decrypted and kept), or one opened before mail taught a protection
// a key, is read again. Every read and keep lets go of what is out of time; a removed account's,
// and all of it when the protections change, go at once.
type openedCache struct {
	mu      sync.Mutex
	entries []openedEntry
}

// get is what reading the message's body raw found, when it is kept, was read since now less
// openedFor, and no key was learned since (learned is the protections' count now).
func (k *openedCache) get(id model.MessageID, account model.AccountID, raw []byte, learned uint64, now time.Time) (wholeRead, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.sweep(now)
	for i, e := range k.entries {
		if e.id != id {
			continue
		}
		if e.account != account || e.learned != learned || !bytes.Equal(e.raw, raw) {
			k.entries = append(k.entries[:i], k.entries[i+1:]...)
			return wholeRead{}, false
		}
		return e.read, true
	}
	return wholeRead{}, false
}

// put keeps what reading the message's body raw found, opened at the protections' count learned
// (taken before it was opened), in place of what was kept of it, the oldest let go of past
// openedKept or openedBytes.
func (k *openedCache) put(id model.MessageID, account model.AccountID, raw []byte, read wholeRead, learned uint64, now time.Time) {
	size := len(raw) + len(read.message.TextBody) + len(read.message.HTMLBody)
	for _, a := range read.message.Attachments {
		size += len(a.Data)
	}
	if size > openedBytes {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.sweep(now)
	kept := k.entries[:0]
	total := size
	for _, e := range k.entries {
		if e.id != id {
			kept = append(kept, e)
			total += e.size
		}
	}
	for len(kept) > 0 && (len(kept) >= openedKept || total > openedBytes) {
		total -= kept[0].size
		kept = kept[1:]
	}
	k.entries = append(kept, openedEntry{id: id, account: account, raw: raw, read: read, size: size, at: now, learned: learned})
}

// sweep lets go of the entries out of time at now, with k.mu held.
func (k *openedCache) sweep(now time.Time) {
	k.entries = slices.DeleteFunc(k.entries, func(e openedEntry) bool { return now.Sub(e.at) > openedFor || now.Before(e.at) })
}

// dropAccount lets go of what is kept of the account's messages.
func (k *openedCache) dropAccount(account model.AccountID) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.entries = slices.DeleteFunc(k.entries, func(e openedEntry) bool { return e.account == account })
}

// clear lets go of everything kept.
func (k *openedCache) clear() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.entries = nil
}

// ProtectionsChanged is told that the protections' keys, certificates or their settings changed:
// a message read whole is opened again at its next read, so what opening it finds (a signature's
// standing, a message now decryptable) is the keys' as they are now.
func (c *Coordinator) ProtectionsChanged() { c.opened.clear() }
