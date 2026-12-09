// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"errors"
	"testing"
	"unicode/utf8"
)

func TestAnAccountIsNamedAfterItsDomain(t *testing.T) {
	for email, want := range map[string]string{
		"goran@brightpost.eu":       "Brightpost",
		"ann@mail.example.co.uk":    "Example",
		"ann@Ekbacken.SE":           "Ekbacken",
		"ann@42letters.com":         "42letters",
		"ann@outlook.com":           "Outlook.com",
		"ann@hotmail.co.uk":         "Outlook.com",
		"ann@gmail.com":             "Gmail",
		"ann@icloud.com":            "iCloud",
		"ann@localhost":             "Localhost",
		"no-at-sign":                "no-at-sign",
		"":                          "",
		"ann@":                      "ann@",
		"ann@xn--rksmrgs-5wao1o.se": "Räksmörgås",
	} {
		if got := DefaultAccountName(email); got != want {
			t.Errorf("DefaultAccountName(%q) = %q, want %q", email, got, want)
		}
	}
}

func TestAnAccountsOwnNameComesBeforeItsDomain(t *testing.T) {
	a := testAccount()
	a.DisplayName = "Anna Svensson"
	if got := a.Name(); got != "Example" {
		t.Fatalf("Name() = %q, want the domain's, not the sender name", got)
	}
	a.Label = "  Work  "
	if got := a.Name(); got != "Work" {
		t.Fatalf("Name() = %q, want the owner's", got)
	}
	a.Label = "   "
	if got := a.Name(); got != "Example" {
		t.Fatalf("Name() = %q, want the domain's for a blank one", got)
	}
}

func TestInitialsAreAtMostThreeCharacters(t *testing.T) {
	for in, want := range map[string]string{"": "", " vk ": "vk", "ABC": "ABC", "Åäö": "Åäö", "1": "1"} {
		got, err := CleanInitials(in)
		if err != nil || got != want {
			t.Errorf("CleanInitials(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"ABCD", "A B", "A\nB", "A\x00"} {
		if _, err := CleanInitials(in); !errors.Is(err, ErrInvalidAccount) {
			t.Errorf("CleanInitials(%q) took it", in)
		}
	}
}

// An address with no domain, or with two at signs, still names its account in text.
func TestAnOddAddressStillNamesItsAccountInText(t *testing.T) {
	for _, email := range []string{"ann@example.org", "@", "a@b@c.."} {
		if name := DefaultAccountName(email); !utf8.ValidString(name) {
			t.Fatalf("DefaultAccountName(%q) = %q, not text", email, name)
		}
	}
}

func TestAnAccountWithLongInitialsIsNotKept(t *testing.T) {
	a := testAccount()
	a.Initials = "ABCD"
	if err := a.Validate(); !errors.Is(err, ErrInvalidAccount) {
		t.Fatalf("Validate() = %v", err)
	}
	a.Initials = "VK"
	if err := a.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
}
