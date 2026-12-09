// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
)

// defaulting is a build whose protection is on for the account with def, recording whether it was
// told of an encrypted original.
type defaulting struct {
	def       Defaults
	off       bool
	encrypted []bool
}

func (d *defaulting) defaults(_ context.Context, _ model.Account, _ string, _ []string, encryptedOriginal bool) (Defaults, bool) {
	d.encrypted = append(d.encrypted, encryptedOriginal)
	return d.def, !d.off
}

// A message that names no protection is sent as the account's defaults say: encrypted (signed
// when it signs) where it encrypts, signed where it only signs, plain where it does neither or
// no protection is on.
func TestNoProtectNamedFollowsTheAccountsDefaults(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	for _, c := range []struct {
		def  Defaults
		off  bool
		want model.ProtectionKind
	}{
		{Defaults{Sign: true, Encrypt: true}, false, model.ProtectEncrypt},
		{Defaults{Encrypt: true}, false, model.ProtectEncryptUnsigned},
		{Defaults{Sign: true}, false, model.ProtectSign},
		// A signature some recipient could not read: signed only inside encryption.
		{Defaults{Sign: true, SignOnlyEncrypted: true}, false, ""},
		{Defaults{Sign: true, Encrypt: true, SignOnlyEncrypted: true}, false, model.ProtectEncrypt},
		{Defaults{}, false, ""},
		{Defaults{Sign: true, Encrypt: true}, true, ""},
	} {
		deps := b.deps()
		deps.Requirement = (&asked{}).requirement
		deps.Defaults = (&defaulting{def: c.def, off: c.off}).defaults
		d, err := Compose(context.Background(), deps, Request{Kind: KindNew, To: []string{"bo@example.org"}, Text: "Hej"})
		if err != nil {
			t.Fatal(err)
		}
		got := model.ProtectionKind("")
		if d.Protection != nil {
			got = d.Protection.Kind
		}
		if got != c.want || d.Unencrypted {
			t.Errorf("%+v off %v: %q, unencrypted %v", c.def, c.off, got, d.Unencrypted)
		}
	}
}

// Encryption that must not be dropped without the owner's word (MustAsk) but can't be done (a key
// missing) leaves the message signed as the account signs and marked unencrypted; without MustAsk
// it is merely not encrypted.
func TestRequiredEncryptionThatCannotBeDoneIsMarkedUnencrypted(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	for _, mustAsk := range []bool{true, false} {
		deps := b.deps()
		deps.Requirement = func(ctx context.Context, a model.Account, sender string, kind model.ProtectionKind, r []string) (model.ProtectionRequirement, error) {
			if kind.Encrypts() {
				return model.ProtectionRequirement{}, &model.KeyMissingError{Recipients: r}
			}
			return (&asked{}).requirement(ctx, a, sender, kind, r)
		}
		deps.Defaults = (&defaulting{def: Defaults{Sign: true, Encrypt: true, MustAsk: mustAsk}}).defaults
		d, err := Compose(context.Background(), deps, Request{Kind: KindNew, To: []string{"bo@example.org"}, Text: "Hej"})
		if err != nil {
			t.Fatal(err)
		}
		if d.Protection == nil || d.Protection.Kind != model.ProtectSign || d.Unencrypted != mustAsk {
			t.Errorf("must ask %v: %+v, unencrypted %v", mustAsk, d.Protection, d.Unencrypted)
		}
	}
}

// Asking for none, or only a signature, where encryption must not be dropped without the owner's
// word marks the message unencrypted; asking for encryption does not.
func TestAskingLessThanRequiredIsMarkedUnencrypted(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	for protect, want := range map[Protect]bool{ProtectNone: true, ProtectSign: true, ProtectEncrypt: false, ProtectBoth: false} {
		deps := b.deps()
		deps.Requirement = (&asked{}).requirement
		deps.Defaults = (&defaulting{def: Defaults{MustAsk: true}}).defaults
		d, err := Compose(context.Background(), deps, Request{Kind: KindNew, To: []string{"bo@example.org"}, Protect: protect})
		if err != nil || d.Unencrypted != want {
			t.Errorf("%s: unencrypted %v, %v", protect, d.Unencrypted, err)
		}
	}
}

// A reply to encrypted mail tells the build so; a reply to plain mail does not.
func TestAReplyTellsTheDefaultsOfAnEncryptedOriginal(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	sealed := b.add(anna, []byte("From: bo@example.org\r\nTo: anna@example.org\r\nSubject: Hemligt\r\nMessage-ID: <s@example.org>\r\n"+
		"Content-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=\"b\"\r\n\r\n"+
		"--b\r\nContent-Type: application/pgp-encrypted\r\n\r\nVersion: 1\r\n--b\r\nContent-Type: application/octet-stream\r\n\r\nx\r\n--b--\r\n"), true)
	plain := b.add(anna, written(t, mime.Outgoing{From: addr("bo@example.org"), To: addrs("anna@example.org"), TextBody: "x"}), true)
	d := &defaulting{}
	deps := b.deps()
	deps.Requirement = (&asked{}).requirement
	deps.Defaults = d.defaults
	for _, id := range []model.MessageID{sealed, plain} {
		if _, err := Compose(context.Background(), deps, Request{Kind: KindReply, From: id, Text: "Svar"}); err != nil {
			t.Fatal(err)
		}
	}
	if len(d.encrypted) != 2 || !d.encrypted[0] || d.encrypted[1] {
		t.Fatalf("told %v", d.encrypted)
	}
}
