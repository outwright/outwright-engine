// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"fmt"
	"strings"
)

// ThreadInput is what threading reads of a message.
type ThreadInput struct {
	MessageID             string
	InReplyTo, References []string
	Subject               string
	Account               AccountID
	FolderPath            string
	UID                   uint32
	// Protected: the message's outer subject says nothing, so it never joins by subject.
	Protected bool
}

// The most references and replies looked up for one message.
const (
	maxThreadReferences = 256
	maxThreadReplies    = 16
)

// ThreadKey is the conversation a message belongs to: the first known id among its references
// and In-Reply-To, as existing knows them. Failing that, a reply (it names ids, none known) joins
// the thread of its normalised subject; anything else starts a thread named by its own Message-ID,
// or, with none, by an id from its account, folder path and uid.
func ThreadKey(m ThreadInput, existing func(messageID string) (ThreadID, bool)) ThreadID {
	refs := m.References[:min(len(m.References), maxThreadReferences)]
	replies := m.InReplyTo[:min(len(m.InReplyTo), maxThreadReplies)]
	for _, named := range [][]string{refs, replies} {
		for _, id := range named {
			if known, ok := existing(id); ok {
				return known
			}
		}
	}
	if len(refs)+len(replies) > 0 && !m.Protected {
		if normal := normalisedSubject(m.Subject); normal != "" {
			return ThreadID("subject:" + normal)
		}
	}
	if m.MessageID != "" {
		return ThreadID(m.MessageID)
	}
	return ThreadID(fmt.Sprintf("local:%s/%s/%d", m.Account, m.FolderPath, m.UID))
}

var replyPrefixes = []string{"re:", "sv:", "fw:", "fwd:", "vb:"}

// normalisedSubject is a subject lowercased, without up to 32 reply and forward prefixes.
func normalisedSubject(subject string) string {
	text := strings.ToLower(strings.TrimSpace(subject))
	for range 32 {
		cut := false
		for _, p := range replyPrefixes {
			if rest, ok := strings.CutPrefix(text, p); ok {
				text, cut = strings.TrimSpace(rest), true
				break
			}
		}
		if !cut {
			break
		}
	}
	return text
}
