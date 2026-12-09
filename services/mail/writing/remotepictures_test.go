// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
)

// A draft shows its pictures from the web only where its editor holds the owner's part alone (its
// quote split off); a draft another client kept, its quote in the body, follows the allowance of
// the sender it answers, as a reply does; one that answers nobody known shows none.
func TestADraftsRemotePicturesFollowWhatItsEditorHolds(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "Anna A")
	allowed := map[string]bool{}
	deps := b.deps()
	deps.PicturesAllowed = func(_ context.Context, row model.MessageRow) bool { return allowed[row.From.Email] }
	deps.Answered = func(_ context.Context, account model.AccountID, header string) (model.MessageRow, bool) {
		for _, r := range b.rows {
			if r.Account == account && r.MessageIDHeader == header {
				return r, true
			}
		}
		return model.MessageRow{}, false
	}
	shown := func(id model.MessageID) bool {
		t.Helper()
		d, err := Compose(context.Background(), deps, Request{Kind: KindDraft, From: id})
		if err != nil {
			t.Fatal(err)
		}
		return d.Start.RemotePictures
	}
	original := b.add(anna, htmlMail(t, `<p>Hej Anna</p>`), true)
	// Another client's draft: the quote in its body, In-Reply-To the original's.
	other := b.add(anna, written(t, mime.Outgoing{From: addr("anna@example.org"), To: addrs("bo@example.org"),
		Subject: "Re: Bild", TextBody: "Svar", HTMLBody: `<p>Svar</p><blockquote><img src="https://example.org/a.png"></blockquote>`,
		InReplyTo: "html@example.org", MessageID: "d1@example.org"}), true)
	if shown(other) {
		t.Error("another client's draft answering a sender not allowed")
	}
	allowed["bo@example.org"] = true
	if !shown(other) {
		t.Error("another client's draft answering a sender allowed")
	}
	lone := b.add(anna, written(t, mime.Outgoing{From: addr("anna@example.org"), To: addrs("bo@example.org"),
		Subject: "Fram", TextBody: "Fram", HTMLBody: `<p>Fram</p><blockquote>citat</blockquote>`, MessageID: "d2@example.org"}), true)
	if shown(lone) {
		t.Error("a draft answering nobody known")
	}
	// Our own draft of a reply: its quote split off, the editor holds the owner's part alone.
	delete(allowed, "bo@example.org")
	ours := compose(t, b, Request{Kind: KindReply, From: original, HTML: `<p>Svar</p>`})
	if !shown(b.add(anna, ours.Raw, true)) {
		t.Error("a draft whose quote was split off")
	}
}
