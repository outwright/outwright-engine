// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestValidateSenderAddresses(t *testing.T) {
	for name, list := range map[string][]SenderAddress{
		"duplicate by case": {{Email: "info@example.org"}, {Email: "INFO@example.org"}},
		"the main address":  {{Email: "Anna@example.org"}},
		"carriage return":   {{Email: "info@example.org\r"}},
		"no at sign":        {{Email: "info.example.org"}},
		"too long":          {{Email: strings.Repeat("a", 243) + "@example.org"}},
		"empty":             {{Email: ""}},
		"newline in name":   {{Email: "info@example.org", Name: "Info\nBcc: x"}},
		"too many": func() []SenderAddress {
			var l []SenderAddress
			for i := range MaxSenderAddresses + 1 {
				l = append(l, SenderAddress{Email: fmt.Sprintf("a%d@example.org", i)})
			}
			return l
		}(),
	} {
		a := testAccount()
		a.Addresses = list
		if err := a.Validate(); !errors.Is(err, ErrInvalidAccount) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	a := testAccount()
	a.Addresses = []SenderAddress{{Email: "info@example.org", Name: "Info"}, {Email: "anna@example.net"}}
	if err := a.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestSendersOrder(t *testing.T) {
	a := testAccount()
	a.DisplayName, a.Signature = "Anna", "-- Anna"
	a.Addresses = []SenderAddress{{Email: "info@example.org", Name: "Info", Signature: "-- Info", OwnSignature: true}}
	want := []SenderAddress{
		{Email: "anna@example.org", Name: "Anna", Signature: "-- Anna", OwnSignature: true},
		{Email: "info@example.org", Name: "Info", Signature: "-- Info", OwnSignature: true},
	}
	if got := a.Senders(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if s, ok := a.Sender("INFO@Example.org"); !ok || s.Email != "info@example.org" {
		t.Fatalf("got %+v %v", s, ok)
	}
	if s, ok := a.Sender("anna@example.org"); !ok || s.Name != "Anna" {
		t.Fatalf("got %+v %v", s, ok)
	}
	if _, ok := a.Sender("other@example.org"); ok {
		t.Fatal("an address not the account's was found")
	}
	a.Email = "Anna@Example.org"
	if got := a.OwnEmails(); !reflect.DeepEqual(got, []string{"anna@example.org", "info@example.org"}) {
		t.Fatalf("got %v", got)
	}
}

func TestSenderAddressesRoundTrip(t *testing.T) {
	a := testAccount()
	a.Addresses = []SenderAddress{{Email: "info@example.org", Name: "Info", Signature: "x", OwnSignature: true}}
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var back Account
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back.Addresses, a.Addresses) {
		t.Fatalf("got %+v", back.Addresses)
	}
}

func TestAnAccountAsOneOfItsAddresses(t *testing.T) {
	a := testAccount()
	a.DisplayName = "Anna"
	a.Addresses = []SenderAddress{{Email: "info@example.org", Name: "Info"}, {Email: "sales@example.org"}}
	if as, ok := a.As("INFO@example.org"); !ok || as.Email != "info@example.org" || as.DisplayName != "Info" || as.ID != a.ID || as.ViewedFrom != a.Email {
		t.Fatalf("as %+v %v", as, ok)
	}
	if as, ok := a.As("sales@example.org"); !ok || as.DisplayName != "Anna" {
		t.Fatalf("as %+v %v", as, ok)
	}
	if as, ok := a.As(""); !ok || as.Email != a.Email || as.ViewedFrom != "" {
		t.Fatalf("as the account itself: %+v %v", as, ok)
	}
	if _, ok := a.As("other@example.org"); ok {
		t.Fatal("an address not the account's")
	}
}
