// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import "testing"

const threadAccount AccountID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"

type threadCase struct {
	messageID     string
	replyTo, refs []string
	subject       string
	uid           uint32
	protected     bool
	known         map[string]ThreadID
}

func (c threadCase) key() ThreadID {
	uid := c.uid
	if uid == 0 {
		uid = 1
	}
	return ThreadKey(ThreadInput{
		MessageID: c.messageID, InReplyTo: c.replyTo, References: c.refs, Subject: c.subject,
		Account: threadAccount, FolderPath: "INBOX", UID: uid, Protected: c.protected,
	}, func(id string) (ThreadID, bool) { t, ok := c.known[id]; return t, ok })
}

func TestThreadJoinsByReferences(t *testing.T) {
	known := ThreadID("root@example.org")
	got := threadCase{
		messageID: "<c@example.org>", replyTo: []string{"<b@example.org>"},
		refs: []string{"<root@example.org>", "<b@example.org>"}, subject: "Re: Hej",
		known: map[string]ThreadID{"<root@example.org>": known},
	}.key()
	if got != known {
		t.Fatalf("got %q", got)
	}
}

func TestAProtectedMessageNeverJoinsBySubject(t *testing.T) {
	a := threadCase{messageID: "<a@example.org>", replyTo: []string{"<x@example.org>"}, subject: "...", protected: true}.key()
	b := threadCase{messageID: "<b@example.org>", refs: []string{"<y@example.org>"}, subject: "...", uid: 2, protected: true}.key()
	if a == b || a != "<a@example.org>" {
		t.Fatalf("a %q b %q", a, b)
	}
}

func TestThreadUsesItsOwnMessageIDWhenNotAReply(t *testing.T) {
	if got := (threadCase{messageID: "<a@example.org>", subject: "Hej"}).key(); got != "<a@example.org>" {
		t.Fatalf("got %q", got)
	}
}

func TestAReplyWithUnknownReferencesFallsBackToTheNormalisedSubject(t *testing.T) {
	a := threadCase{messageID: "<a@example.org>", replyTo: []string{"<x@example.org>"}, subject: "Sv: VB: Möte"}.key()
	b := threadCase{messageID: "<b@example.org>", refs: []string{"<y@example.org>"}, subject: "Re: Möte"}.key()
	if a != b || a == "<a@example.org>" {
		t.Fatalf("a %q b %q", a, b)
	}
}

func TestAMessageWithoutIDGetsADeterministicLocalID(t *testing.T) {
	a := threadCase{subject: "Hej", uid: 7}.key()
	if a != (threadCase{subject: "Hej", uid: 7}).key() || a == (threadCase{subject: "Hej", uid: 8}).key() {
		t.Fatalf("got %q", a)
	}
}

// TestThreadKeyLooksAtBoundedReferences: a message naming thousands of ids is looked up at most
// 256 references and 16 replies deep.
func TestThreadKeyLooksAtBoundedReferences(t *testing.T) {
	refs := make([]string, 5000)
	for i := range refs {
		refs[i] = "<r@example.org>"
	}
	lookups := 0
	ThreadKey(ThreadInput{References: refs, InReplyTo: refs, Subject: "x", Account: threadAccount, UID: 1},
		func(string) (ThreadID, bool) { lookups++; return "", false })
	if lookups != 256+16 {
		t.Fatalf("%d lookups", lookups)
	}
}
