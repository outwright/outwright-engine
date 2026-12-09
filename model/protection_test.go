// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

// ProtectionRequirementTests.encryptUnsignedDecodesAndOldKindsStillDo, and the store's
// aRequirementKeptBeforeKindsIsEncrypt: a requirement kept before there were kinds asks for
// encryption, as it did then; every kind comes back as it was kept.
func TestARequirementKeptBeforeKindsAsksForEncryption(t *testing.T) {
	var old ProtectionRequirement
	if err := json.Unmarshal([]byte(`{"protection":"test","recipients":["a@example.org"],"plainChosen":false}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.Kind != ProtectEncrypt || old.Protection != "test" || !reflect.DeepEqual(old.Recipients, []string{"a@example.org"}) {
		t.Fatalf("got %+v", old)
	}
	for _, kind := range []ProtectionKind{ProtectEncrypt, ProtectEncryptUnsigned, ProtectSign} {
		r := ProtectionRequirement{Protection: "p", Recipients: []string{"a@example.org"}, Kind: kind}
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		var back ProtectionRequirement
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(back, r) {
			t.Errorf("%s came back as %+v", kind, back)
		}
	}
}

// A kind this build does not know is no requirement: it is refused, never read as plain.
func TestAnUnknownKindIsRefused(t *testing.T) {
	var r ProtectionRequirement
	if err := json.Unmarshal([]byte(`{"protection":"p","kind":"shout"}`), &r); err == nil {
		t.Fatalf("read as %+v", r)
	}
}

func TestTheRecipientSetIsLowerCaseSortedAndWithoutRepeats(t *testing.T) {
	got := RecipientSet([]Address{{Email: "Cy@Example.org"}, {Email: "bo@example.org"}}, []Address{{Email: "cy@example.org"}})
	if !reflect.DeepEqual(got, []string{"bo@example.org", "cy@example.org"}) {
		t.Fatalf("got %v", got)
	}
}

func TestAMissingKeyNamesItsRecipientsAndIsOne(t *testing.T) {
	err := error(&KeyMissingError{Recipients: []string{"cy@example.org"}})
	var missing *KeyMissingError
	if !errors.Is(err, ErrKeyMissing) || !errors.As(err, &missing) || missing.Recipients[0] != "cy@example.org" {
		t.Fatalf("got %v", err)
	}
}
