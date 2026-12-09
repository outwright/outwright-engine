// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail/writing"
)

func ranked(id model.ProtectionID, rank int) *fakeProtection {
	return &fakeProtection{id: id, rank: &rank}
}

// The protection the account's settings rank highest writes (S/MIME chosen for compose over
// OpenPGP, or the other way round); with none ranked, the first registered.
func TestTheHighestRankedProtectionWrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	recipients := []string{"bo@example.org"}
	for _, c := range []struct {
		list []Protection
		want model.ProtectionID
	}{
		{[]Protection{ranked("openpgp", 1), ranked("smime", 2)}, "smime"},
		{[]Protection{ranked("openpgp", 1), ranked("smime", 0)}, "openpgp"},
		{[]Protection{&fakeProtection{id: "openpgp"}, ranked("smime", 0)}, "smime"},
		{[]Protection{&fakeProtection{id: "openpgp"}, &fakeProtection{id: "smime"}}, "openpgp"},
	} {
		p := NewProtections(c.list...)
		r, err := p.Requirement(ctx, model.Account{}, "", model.ProtectEncrypt, recipients)
		if err != nil || r.Protection != c.want {
			t.Errorf("%v: %q %v", ids(c.list), r.Protection, err)
		}
	}
}

// When the chosen protection lacks a recipient's key, the other that serves the account is
// tried; when every one lacks keys, the chosen one's missing keys are named.
func TestAKeyMissingFromOneProtectionTriesTheOther(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	smime, pgp := ranked("smime", 2), ranked("openpgp", 1)
	smime.missing = []string{"bo@example.org"}
	p := NewProtections(pgp, smime)
	r, err := p.Requirement(ctx, model.Account{}, "", model.ProtectEncrypt, []string{"bo@example.org"})
	if err != nil || r.Protection != "openpgp" {
		t.Fatalf("got %q %v", r.Protection, err)
	}
	pgp.missing = []string{"bo@example.org", "cy@example.org"}
	_, err = p.Requirement(ctx, model.Account{}, "", model.ProtectEncrypt, []string{"bo@example.org"})
	var missing *model.KeyMissingError
	if !errors.As(err, &missing) || !reflect.DeepEqual(missing.Recipients, smime.missing) {
		t.Fatalf("got %v", err)
	}
}

// A message naming no protection follows the defaults of the protection that writes from the
// account; with none set up for it, it goes plain.
func TestDefaultsAreTheWritingProtections(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	smime, pgp := ranked("smime", 2), ranked("openpgp", 1)
	smime.defaults, pgp.defaults = writing.Defaults{Encrypt: true}, writing.Defaults{Sign: true}
	if got, ok := NewProtections(pgp, smime).Defaults(ctx, model.Account{}, "", nil, false); !ok || got != smime.defaults {
		t.Errorf("got %+v %v", got, ok)
	}
	if _, ok := NewProtections(&fakeProtection{id: "openpgp"}).Defaults(ctx, model.Account{}, "", nil, false); ok {
		t.Error("defaults from a protection not set up for the account")
	}
}

func ids(list []Protection) []model.ProtectionID {
	out := []model.ProtectionID{}
	for _, p := range list {
		out = append(out, p.ID())
	}
	return out
}
