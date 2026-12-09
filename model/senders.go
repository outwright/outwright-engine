// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"fmt"
	"strings"
)

// SenderAddress is an address an account sends from: its own, or one of the extra ones the
// owner added. OwnSignature is the address having its own signature; else it signs with the
// account's.
type SenderAddress struct {
	Email        string `json:"email"`
	Name         string `json:"name"`
	Signature    string `json:"signature,omitempty"`
	OwnSignature bool   `json:"ownSignature,omitempty"`
}

// MaxSenderAddresses is how many extra addresses an account keeps.
const MaxSenderAddresses = 50

// The longest address (RFC 5321 §4.5.3.1.3's path less its brackets) and name kept.
const (
	maxSenderEmail = 254
	maxSenderName  = 256
)

// Senders is every address the account sends from: its own first, then the extra ones.
func (a Account) Senders() []SenderAddress {
	out := make([]SenderAddress, 0, 1+len(a.Addresses))
	out = append(out, SenderAddress{Email: a.Email, Name: a.DisplayName, Signature: a.Signature, OwnSignature: true})
	return append(out, a.Addresses...)
}

// Sender is the account's address that is email, compared without case.
func (a Account) Sender(email string) (SenderAddress, bool) {
	for _, s := range a.Senders() {
		if strings.EqualFold(s.Email, email) {
			return s, true
		}
	}
	return SenderAddress{}, false
}

// OwnEmails is every address of the account, lowercased, its own first.
func (a Account) OwnEmails() []string {
	out := make([]string, 0, 1+len(a.Addresses))
	for _, s := range a.Senders() {
		out = append(out, strings.ToLower(s.Email))
	}
	return out
}

// CheckSenderAddress is whether s can be kept as an extra address: a plain address within the
// length limits, and nothing that would break a header line in it or its name.
func CheckSenderAddress(s SenderAddress) error {
	at := strings.LastIndexByte(s.Email, '@')
	switch {
	case len(s.Email) > maxSenderEmail || at <= 0 || at == len(s.Email)-1:
		return fmt.Errorf("%w: sender address %q", ErrInvalidAccount, s.Email)
	case strings.ContainsAny(s.Email, "\r\n\x00 \t<>,;\""):
		return fmt.Errorf("%w: sender address %q", ErrInvalidAccount, s.Email)
	case len(s.Name) > maxSenderName || strings.ContainsAny(s.Name, "\r\n\x00"):
		return fmt.Errorf("%w: sender name", ErrInvalidAccount)
	}
	return nil
}

// validateSenders: within the cap, each a valid address, none twice and none the account's own.
func (a Account) validateSenders() error {
	if len(a.Addresses) > MaxSenderAddresses {
		return fmt.Errorf("%w: %d sender addresses", ErrInvalidAccount, len(a.Addresses))
	}
	seen := map[string]bool{strings.ToLower(a.Email): true}
	for _, s := range a.Addresses {
		if err := CheckSenderAddress(s); err != nil {
			return err
		}
		key := strings.ToLower(s.Email)
		if seen[key] {
			return fmt.Errorf("%w: sender address %q twice", ErrInvalidAccount, s.Email)
		}
		seen[key] = true
	}
	return nil
}

// As is the account seen as sending from email, one of its addresses ("" for its own): its Email
// that address and its DisplayName the name it sends under (the account's when it has none);
// false when email is not the account's.
func (a Account) As(email string) (Account, bool) {
	if email == "" {
		return a, true
	}
	s, ok := a.Sender(email)
	if !ok {
		return Account{}, false
	}
	as := a
	if !strings.EqualFold(s.Email, a.Email) {
		as.ViewedFrom = a.Email
	}
	as.Email = s.Email
	if s.Name != "" {
		as.DisplayName = s.Name
	}
	return as, true
}
