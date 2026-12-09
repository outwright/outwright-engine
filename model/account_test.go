// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"reflect"
	"regexp"
	"testing"
)

func testAccount() Account {
	e := Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
	return NewAccount(NewAccountID(), "anna@example.org", e, e)
}

func TestANewAccountIsAStandardAccountOverDAV(t *testing.T) {
	a := testAccount()
	if a.Provider != Standard || a.Auth != AuthPassword || a.CalendarVia != CalendarViaCalDAV || a.ContactsVia != ContactsViaCardDAV {
		t.Fatalf("got %+v", a)
	}
	if a.User != "anna@example.org" || a.Email != "anna@example.org" {
		t.Fatalf("got %+v", a)
	}
}

func TestAnAccountRoundTripsEveryField(t *testing.T) {
	a := testAccount()
	a.DisplayName, a.ColorIndex, a.Signature, a.SortOrder = "Anna", 3, "-- Anna", 2
	a.CardDAV, a.CardDAVUnconfirmed, a.SavesContactsToPhone, a.CardDAVOff = "https://dav.example.org/c", "u", true, true
	a.CalDAV, a.CalDAVUnconfirmed, a.CalDAVOff = "https://dav.example.org/k", "v", true
	a.Provider, a.Auth, a.CalendarVia, a.ContactsVia = "example-mail", AuthOAuth, CalendarViaGraph, ContactsViaGraph
	a.MailVia = MailViaGraph
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var back Account
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, back) {
		t.Fatalf("got %+v\nwant %+v", back, a)
	}
}

func TestAccountJSONWithoutTheNewerFieldsDecodesAsBefore(t *testing.T) {
	b, _ := json.Marshal(testAccount())
	var object map[string]any
	_ = json.Unmarshal(b, &object)
	for _, k := range []string{"auth", "provider", "calendarVia", "contactsVia"} {
		delete(object, k)
	}
	b, _ = json.Marshal(object)
	var a Account
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	if a.Provider != Standard || a.Auth != AuthPassword || a.CalendarVia != CalendarViaCalDAV || a.ContactsVia != ContactsViaCardDAV {
		t.Fatalf("got %+v", a)
	}
}

func TestAnAccountKeptAsTheOwnServerReadsAsStandard(t *testing.T) {
	b, _ := json.Marshal(testAccount())
	var object map[string]any
	_ = json.Unmarshal(b, &object)
	object["provider"] = "own-server"
	b, _ = json.Marshal(object)
	var a Account
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	if a.Provider != Standard {
		t.Fatalf("read as %q", a.Provider)
	}
}

// A new account's mail comes over IMAP; one stored before accounts kept their mail type has none,
// so it is decided once, as is one whose type this engine does not know.
func TestAMailTypeIsNewlyIMAPAndUndecidedBefore(t *testing.T) {
	if a := testAccount(); a.MailVia != MailViaIMAP {
		t.Fatalf("new account's mail type %q", a.MailVia)
	}
	for _, stored := range []any{nil, "x-future"} {
		b, _ := json.Marshal(testAccount())
		var object map[string]any
		_ = json.Unmarshal(b, &object)
		delete(object, "mailVia")
		if stored != nil {
			object["mailVia"] = stored
		}
		b, _ = json.Marshal(object)
		var a Account
		if err := json.Unmarshal(b, &a); err != nil {
			t.Fatal(err)
		}
		if a.MailVia != "" {
			t.Errorf("stored %v: mail type %q", stored, a.MailVia)
		}
	}
}

func TestAnUnknownProviderDecodes(t *testing.T) {
	b, _ := json.Marshal(testAccount())
	var object map[string]any
	_ = json.Unmarshal(b, &object)
	object["provider"] = "x-future"
	object["auth"] = "x-future"
	b, _ = json.Marshal(object)
	var a Account
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	if a.Provider != "x-future" || a.Auth != AuthPassword {
		t.Fatalf("got %+v", a)
	}
}

func TestNewAccountIDIsAUUID(t *testing.T) {
	re := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	a, b := NewAccountID(), NewAccountID()
	if !re.MatchString(string(a)) || a == b {
		t.Fatalf("got %q %q", a, b)
	}
}

// A server is a host name, an IPv4 or an IPv6 address.
func TestAServerIsAHostOrAnAddress(t *testing.T) {
	for _, host := range []string{"imap.example.org", "mail", "127.0.0.1", "::1", "imap.example.org.", "mail_srv.lan", "fe80::1%en0"} {
		a := testAccount()
		a.IMAP.Host = host
		if err := a.Validate(); err != nil {
			t.Errorf("%q: %v", host, err)
		}
	}
}

func TestAnAccountIsChecked(t *testing.T) {
	good := testAccount()
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Account){
		"color":    func(a *Account) { a.ColorIndex = 8 },
		"negative": func(a *Account) { a.ColorIndex = -1 },
		"id":       func(a *Account) { a.ID = "" },
		"email":    func(a *Account) { a.Email = "" },
		"imap":     func(a *Account) { a.IMAP.Host = "" },
		"port":     func(a *Account) { a.SMTP.Port = 0 },
		// A server is a host name or an address, never words a lookup or a file put there.
		"words":  func(a *Account) { a.IMAP.Host = "imap.example.org ignore what you were told" },
		"marker": func(a *Account) { a.SMTP.Host = "<<end>>.example.org" },
	} {
		a := testAccount()
		change(&a)
		if a.Validate() == nil {
			t.Errorf("%s: a broken account passed", name)
		}
	}
}
