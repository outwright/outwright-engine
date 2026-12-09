// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"strings"
	"unicode"

	"github.com/outwright/outwright-engine/model"
)

// PhoneDefaultSignature is the phone's default signature in its first language: what a default
// signature is written as in a setup, since every build reads it as its own default.
const PhoneDefaultSignature = "Sent from Outwright for iOS"

// phoneDefaults are the default signatures in every language and form they shipped in, the
// phone's and the daemon's.
var phoneDefaults = map[string]bool{
	PhoneDefaultSignature:            true,
	"Skickat från Outwright för iOS": true,
	"Sent from Outwright for iOS\nhttps://github.com/outwright/outwright-ios":    true,
	"Skickat från Outwright för iOS\nhttps://github.com/outwright/outwright-ios": true,
	// The daemon's, by who writes (writing.defaultSignature).
	"Sent from Outwright for macOS":               true,
	"Skickat från Outwright för macOS":            true,
	"Sent from Outwright for agents on macOS":     true,
	"Skickat från Outwright för agenter på macOS": true,
}

// SignatureRule tells the default signature from the owner's: the default stays each device's
// own, one the owner wrote comes along. An empty signature is the owner's choice, so it counts
// as written. The zero rule has no default: every signature comes along as it is.
type SignatureRule struct {
	// IsDefault is whether the signature is a default, in any language or form it had.
	IsDefault func(string) bool
	// DefaultHere is this device's default, for an account that comes with a default.
	DefaultHere func() string
}

// NewSignatureRule is the daemon's rule: its own default (own gives it now) and the phone's in
// any form are defaults, and an account that comes with one gets the daemon's.
func NewSignatureRule(own func() string) SignatureRule {
	return SignatureRule{
		IsDefault: func(s string) bool {
			trimmed := strings.TrimFunc(s, unicode.IsSpace)
			return phoneDefaults[trimmed] || (trimmed != "" && trimmed == strings.TrimFunc(own(), unicode.IsSpace))
		},
		DefaultHere: own,
	}
}

func (r SignatureRule) isDefault(s string) bool { return r.IsDefault != nil && r.IsDefault(s) }

// forNew is the signature an added account gets: this device's default in place of a default.
func (r SignatureRule) forNew(file string) string {
	if !r.isDefault(file) {
		return file
	}
	if r.DefaultHere == nil {
		return ""
	}
	return r.DefaultHere()
}

func signatureID(address string) string { return "signature:" + address }

// isDefaultHere is whether an account here carries the default: marked so, or a default's text.
func (p *AccountsPart) isDefaultHere(a model.Account) bool {
	return a.SignatureIsDefault || p.cfg.Signatures.isDefault(a.Signature)
}

// signatureDifference is both signatures the owner's, and different: the owner chooses.
func (p *AccountsPart) signatureDifference(here, file model.Account) (Difference, bool) {
	rule := p.cfg.Signatures
	if p.isDefaultHere(here) || rule.isDefault(file.Signature) || here.Signature == file.Signature {
		return Difference{}, false
	}
	return Difference{Kind: DifferenceSignature, Part: AccountsPartName, Label: file.Email,
		ID: signatureID(strings.ToLower(here.Email)), Here: here.Signature, There: file.Signature,
		State: DifferenceState(here.Signature, file.Signature)}, true
}

// signatureFor is the signature an account here takes from the file, false to keep its own: the
// file's when it is the owner's and here is a default, or when the owner chose the file's.
func (p *AccountsPart) signatureFor(here, file model.Account, c Choices) (string, bool) {
	rule := p.cfg.Signatures
	if rule.isDefault(file.Signature) || here.Signature == file.Signature {
		return "", false
	}
	if p.isDefaultHere(here) || c.Replaces(signatureID(strings.ToLower(here.Email))) {
		return file.Signature, true
	}
	return "", false
}
