// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// ProtectionKind is what a protection does to a message.
type ProtectionKind string

// The kinds of protection.
const (
	// ProtectEncrypt: readable only by its recipients, and signed.
	ProtectEncrypt ProtectionKind = "encrypt"
	// ProtectEncryptUnsigned: readable only by its recipients, not signed.
	ProtectEncryptUnsigned ProtectionKind = "encryptUnsigned"
	// ProtectSign: readable by anyone, and shown to be from the owner. Nothing is hidden, so
	// nothing is decided per recipient.
	ProtectSign ProtectionKind = "sign"
)

// Valid is whether the kind is one of the kinds.
func (k ProtectionKind) Valid() bool {
	return k == ProtectEncrypt || k == ProtectEncryptUnsigned || k == ProtectSign
}

// Encrypts is whether the kind hides the message from all but its recipients.
func (k ProtectionKind) Encrypts() bool { return k == ProtectEncrypt || k == ProtectEncryptUnsigned }

// ProtectionRequirement is what a draft has been asked to be sent with, and for whom that was
// decided.
type ProtectionRequirement struct {
	// Protection is the id of the registered protection asked for.
	Protection ProtectionID `json:"protection"`
	// Recipients are lower-case and sorted: the recipients this was decided for.
	Recipients []string `json:"recipients"`
	// PlainChosen: the owner chose to send it plain to exactly Recipients.
	PlainChosen bool           `json:"plainChosen"`
	Kind        ProtectionKind `json:"kind"`
}

// UnmarshalJSON reads a requirement kept before there were kinds as asking for encryption, as it
// did then. A kind this build does not know is refused, never read as plain.
func (r *ProtectionRequirement) UnmarshalJSON(data []byte) error {
	type kept ProtectionRequirement
	var k kept
	if err := json.Unmarshal(data, &k); err != nil {
		return err
	}
	if k.Kind == "" {
		k.Kind = ProtectEncrypt
	}
	if !k.Kind.Valid() {
		return errors.New("model: unknown kind of protection")
	}
	*r = ProtectionRequirement(k)
	return nil
}

// RecipientSet is who a message goes to as a requirement records it: lower-case, sorted, without
// repeats.
func RecipientSet(lists ...[]Address) []string {
	out := []string{}
	for _, list := range lists {
		for _, a := range list {
			out = append(out, strings.ToLower(a.Email))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// ErrProtectionUnavailable: the protection a message asks for is not in this build, or cannot
// protect it.
var ErrProtectionUnavailable = errors.New("protection_unavailable")

// ErrKeyMissing matches every KeyMissingError.
var ErrKeyMissing = errors.New("protection_key_missing")

// KeyMissingError is a protection lacking what it needs of some recipients (their keys).
type KeyMissingError struct {
	// Recipients are the addresses it lacks something of.
	Recipients []string
}

func (e *KeyMissingError) Error() string { return ErrKeyMissing.Error() }

// Is makes it an ErrKeyMissing.
func (e *KeyMissingError) Is(target error) bool { return target == ErrKeyMissing }
