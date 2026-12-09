// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// asked is a registry that answers every requirement, recording what it was asked.
type asked struct {
	kinds      []model.ProtectionKind
	recipients [][]string
	err        error
}

func (a *asked) requirement(_ context.Context, _ model.Account, _ string, kind model.ProtectionKind, recipients []string) (model.ProtectionRequirement, error) {
	a.kinds = append(a.kinds, kind)
	a.recipients = append(a.recipients, recipients)
	if a.err != nil {
		return model.ProtectionRequirement{}, a.err
	}
	return model.ProtectionRequirement{Protection: "test", Recipients: recipients, Kind: kind}, nil
}

// Each protection asked for is the registry's requirement for every recipient, kept with the draft.
func TestAProtectedWriteCarriesTheRegistrysRequirement(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	for protect, kind := range map[Protect]model.ProtectionKind{
		ProtectSign: model.ProtectSign, ProtectEncrypt: model.ProtectEncryptUnsigned, ProtectBoth: model.ProtectEncrypt,
	} {
		a := &asked{}
		deps := b.deps()
		deps.Requirement = a.requirement
		d, err := Compose(context.Background(), deps, Request{Kind: KindNew, To: []string{"Cy@example.org, bo@example.org"},
			Bcc: []string{"dee@example.org"}, Text: "Hej", Protect: protect})
		if err != nil {
			t.Fatalf("%s: %v", protect, err)
		}
		want := []string{"bo@example.org", "cy@example.org", "dee@example.org"}
		if !reflect.DeepEqual(a.kinds, []model.ProtectionKind{kind}) || !reflect.DeepEqual(a.recipients, [][]string{want}) {
			t.Errorf("%s asked %v for %v", protect, a.kinds, a.recipients)
		}
		if d.Protection == nil || d.Protection.Kind != kind || d.Protection.Protection != "test" {
			t.Errorf("%s: kept %+v", protect, d.Protection)
		}
	}
}

func TestAPlainWriteAsksNoProtection(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	for _, protect := range []Protect{"", ProtectNone} {
		a := &asked{}
		deps := b.deps()
		deps.Requirement = a.requirement
		d, err := Compose(context.Background(), deps, Request{Kind: KindNew, To: []string{"bo@example.org"}, Protect: protect})
		if err != nil || d.Protection != nil || len(a.kinds) != 0 {
			t.Errorf("%q: %+v, asked %v, %v", protect, d.Protection, a.kinds, err)
		}
	}
}

// Without a protection in the build, a protected write is refused, never written plain.
func TestAProtectedWriteWithoutAProtectionIsRefused(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	for _, protect := range []Protect{ProtectSign, ProtectEncrypt, ProtectBoth} {
		_, err := Compose(context.Background(), b.deps(), Request{Kind: KindNew, To: []string{"bo@example.org"}, Protect: protect})
		if !errors.Is(err, model.ErrProtectionUnavailable) {
			t.Errorf("%s: %v", protect, err)
		}
	}
}

// A recipient the protection has nothing for refuses the write, naming who.
func TestAMissingKeyRefusesTheWrite(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	deps := b.deps()
	deps.Requirement = (&asked{err: &model.KeyMissingError{Recipients: []string{"cy@example.org"}}}).requirement
	_, err := Compose(context.Background(), deps, Request{Kind: KindNew, To: []string{"bo@example.org", "cy@example.org"}, Protect: ProtectBoth})
	var missing *model.KeyMissingError
	if !errors.As(err, &missing) || !reflect.DeepEqual(missing.Recipients, []string{"cy@example.org"}) {
		t.Fatalf("got %v", err)
	}
}

func TestAnUnknownProtectIsRefused(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	if _, err := Compose(context.Background(), b.deps(), Request{Kind: KindNew, Protect: "shout"}); !errors.Is(err, ErrUnknownProtect) {
		t.Fatalf("got %v", err)
	}
}

// A draft written again keeps what it was asked to be sent with unless the request says otherwise.
func TestADraftWrittenAgainKeepsItsProtection(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	first := compose(t, b, Request{Kind: KindNew, To: []string{"bo@example.org"}, Text: "Utkast"})
	draft := b.add(anna, first.Raw, true)
	kept := &model.ProtectionRequirement{Protection: "test", Recipients: []string{"bo@example.org"}, Kind: model.ProtectEncrypt}
	b.protections = map[model.MessageID]*model.ProtectionRequirement{draft: kept}
	again := compose(t, b, Request{Kind: KindDraft, From: draft, Text: "Utkast, klart"})
	if !reflect.DeepEqual(again.Protection, kept) {
		t.Fatalf("kept %+v", again.Protection)
	}
	plain := compose(t, b, Request{Kind: KindDraft, From: draft, Protect: ProtectNone})
	if plain.Protection != nil {
		t.Fatalf("kept %+v", plain.Protection)
	}
}
