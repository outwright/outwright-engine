// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/calendar"
)

// A setup file's parts are written on one device and read on another: the accounts with their
// secrets, the calendar subscriptions and what a build does not know, with each skip named.
func TestSetupFileRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := newAccountsSender(t)
	content := s.content(t, "client-a")

	if !t.Run("accounts move with their secrets, their names and initials, their sender addresses and their mail type", func(t *testing.T) {
		here := newDevice(t)
		part := receiver(here.store, here.secrets, receiverOptions{})
		items, err := part.Summary(content)
		if err != nil || len(items) != 2 {
			t.Fatalf("summary %v %v", items, err)
		}
		r := importAll(part, content)
		if len(r.Added) != 2 || len(r.Skipped) != 0 || len(r.SignInAgain) != 0 {
			t.Errorf("report %+v", r)
		}
		if got, want := accountsOf(t, here.store), accountsOf(t, s.store); !reflect.DeepEqual(got, want) {
			t.Errorf("accounts\n got %+v\nwant %+v", got, want)
		}
		if secretOf(t, here.secrets, accounts.PasswordKey(s.password.ID)) != "hunter2" || secretOf(t, here.secrets, accounts.RefreshKey(s.oauth.ID)) != "refresh-1" {
			t.Error("a secret did not come along")
		}

		list := []model.SenderAddress{{Email: "info@example.org", Name: "Info", Signature: "-- Info", OwnSignature: true}}
		withAddresses(t, s, list...)
		carried := newDevice(t)
		importAll(receiver(carried.store, carried.secrets, receiverOptions{}), s.content(t, "client-a"))
		if got := addressesHere(t, carried, "pat@example.org"); !reflect.DeepEqual(got, list) {
			t.Errorf("addresses %+v", got)
		}
		broken := bytes.Replace(s.content(t, "client-a"), []byte(`"info@example.org"`), []byte(`"info\r\n@example.org"`), 1)
		drop := newDevice(t)
		if r := importAll(receiver(drop.store, drop.secrets, receiverOptions{}), broken); len(r.Added) != 2 || len(addressesHere(t, drop, "pat@example.org")) != 0 {
			t.Errorf("a broken address was kept or took the account along: %+v", r)
		}
		s.password.Addresses = nil
		mustSave(t, s.store, s.password)

		named := newDevice(t)
		a := passwordAccount("lena@example.org")
		a.Label, a.Initials = "Work", "WK"
		mustSave(t, named.store, a)
		mustSet(t, named.secrets, accounts.PasswordKey(a.ID), "pw")
		file, err := NewAccountsPart(AccountsConfig{Store: named.store, Secrets: named.secrets, Providers: providers(true, "client-a")}).Export(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string][]map[string]any
		if err := json.Unmarshal(file, &doc); err != nil {
			t.Fatal(err)
		}
		doc["accounts"][0]["account"].(map[string]any)["initials"] = "TOO LONG"
		bad, _ := json.Marshal(doc)
		twice := newDevice(t)
		if r := importAll(receiver(twice.store, twice.secrets, receiverOptions{}), bad); len(r.Added) != 1 {
			t.Fatalf("report %+v", r)
		}
		if got := accountsOf(t, twice.store)[0]; got.Label != "Work" || got.Initials != "" {
			t.Errorf("came as %q, %q", got.Label, got.Initials)
		}

		graph := accounts.NewRegistry(accounts.Standard{}, graphCloud{cloudProvider{clientID: "client-a"}})
		viaGraph := newDevice(t)
		importAll(NewAccountsPart(AccountsConfig{Store: viaGraph.store, Secrets: viaGraph.secrets, Providers: graph}), content)
		for _, a := range accountsOf(t, viaGraph.store) {
			if a.MailVia != model.MailViaIMAP {
				t.Errorf("%s came as %q", a.Email, a.MailVia)
			}
		}
		var docs map[string][]map[string]any
		if err := json.Unmarshal(content, &docs); err != nil {
			t.Fatal(err)
		}
		for _, e := range docs["accounts"] {
			account, _ := e["account"].(map[string]any)
			if _, ok := account["mailVia"]; !ok {
				t.Fatalf("exported without its mail type: %v", account)
			}
			delete(account, "mailVia")
		}
		without, _ := json.Marshal(docs)
		old := newDevice(t)
		importAll(NewAccountsPart(AccountsConfig{Store: old.store, Secrets: old.secrets, Providers: graph}), without)
		want := map[string]model.MailVia{"olle@example.org": model.MailViaGraph, "pat@example.org": model.MailViaIMAP}
		for _, a := range accountsOf(t, old.store) {
			if a.MailVia != want[a.Email] {
				t.Errorf("a file without a mail type: %s came as %q", a.Email, a.MailVia)
			}
		}
	}) {
		return
	}

	if !t.Run("a notification switch moves with an added account only, one that cannot be set is reported, one never set stays off", func(t *testing.T) {
		on := newAccountsSender(t)
		_ = on.notifications.SetNotifies(ctx, on.password.ID, true)
		with := on.content(t, "client-a")
		here := newDevice(t)
		importAll(receiver(here.store, here.secrets, receiverOptions{notifications: here.notifications}), with)
		if got, _ := here.notifications.Notifies(ctx, on.password.ID); !got {
			t.Error("the file's switch did not come along")
		}
		other := newDevice(t)
		own := passwordAccount("pat@example.org")
		mustSave(t, other.store, own)
		importAll(receiver(other.store, other.secrets, receiverOptions{notifications: other.notifications}), with)
		if got, _ := other.notifications.Notifies(ctx, own.ID); got {
			t.Error("the account here took the file's switch")
		}
		stuck := newDevice(t)
		stuck.notifications.err = errors.New("cannot")
		r := importAll(receiver(stuck.store, stuck.secrets, receiverOptions{notifications: stuck.notifications}), with)
		if len(r.Added) != 2 || !reflect.DeepEqual(r.NotificationsOff, []Item{accountItem("pat@example.org")}) {
			t.Errorf("report %+v", r)
		}
		never := newDevice(t)
		importAll(receiver(never.store, never.secrets, receiverOptions{notifications: never.notifications}), content)
		for id, set := range never.notifications.on {
			if set {
				t.Errorf("%s switched on", id)
			}
		}
	}) {
		return
	}

	if !t.Run("an address here, a missing provider, another client, a failing account and an account that cannot be removed are skipped as they are", func(t *testing.T) {
		here := newDevice(t)
		mustSave(t, here.store, passwordAccount("PAT@example.org"))
		r := importAll(receiver(here.store, here.secrets, receiverOptions{}), content)
		if !reflect.DeepEqual(r.Skipped, []Skip{{Item: accountItem("pat@example.org"), Reason: AlreadyHere}}) || !reflect.DeepEqual(r.Added, []Item{accountItem("olle@example.org")}) ||
			secretOf(t, here.secrets, accounts.PasswordKey(s.password.ID)) != "" {
			t.Errorf("an existing address: %+v", r)
		}
		missing := newDevice(t)
		r = importAll(receiver(missing.store, missing.secrets, receiverOptions{withoutCloud: true}), content)
		if !reflect.DeepEqual(r.Skipped, []Skip{{Item: accountItem("olle@example.org"), Reason: NotInThisBuild}}) || !slices.Equal(emails(accountsOf(t, missing.store)), []string{"pat@example.org"}) {
			t.Errorf("a provider missing: %+v", r)
		}
		other := newDevice(t)
		r = importAll(receiver(other.store, other.secrets, receiverOptions{clientID: "client-b"}), content)
		olle := accountItem("olle@example.org")
		if !slices.Contains(r.Added, olle) || !reflect.DeepEqual(r.SignInAgain, []Item{olle}) || secretOf(t, other.secrets, accounts.RefreshKey(s.oauth.ID)) != "" {
			t.Errorf("another client: %+v", r)
		}
		failing := newDevice(t)
		r = importAll(receiver(failing.store, refusingSecrets{Secrets: failing.secrets, refused: accounts.PasswordKey(s.password.ID)}, receiverOptions{}), content)
		if !reflect.DeepEqual(r.Skipped, []Skip{{Item: accountItem("pat@example.org"), Reason: Failed}}) || !slices.Equal(emails(accountsOf(t, failing.store)), []string{"olle@example.org"}) {
			t.Errorf("a failed account did not roll back: %+v", r)
		}
		kept := newDevice(t)
		r = importAll(receiver(keepingStore{kept.store}, refusingSecrets{Secrets: kept.secrets, refused: accounts.PasswordKey(s.password.ID)}, receiverOptions{}), content)
		pat := accountItem("pat@example.org")
		if len(r.Skipped) != 0 || !slices.Contains(r.Added, pat) || !reflect.DeepEqual(r.SignInAgain, []Item{pat}) {
			t.Errorf("an account that cannot be removed: %+v", r)
		}
		ordered := newDevice(t)
		first := passwordAccount("own@example.org")
		first.SortOrder = 5
		mustSave(t, ordered.store, first)
		importAll(receiver(ordered.store, ordered.secrets, receiverOptions{}), content)
		if got, want := emails(accountsOf(t, ordered.store)), append([]string{"own@example.org"}, emails(accountsOf(t, s.store))...); !reflect.DeepEqual(got, want) {
			t.Errorf("order %v, want %v", got, want)
		}
		newer := newDevice(t)
		part := receiver(newer.store, newer.secrets, receiverOptions{})
		if r := part.Import(ctx, content, part.Version()+1, Choices{}); len(r.Added) != 0 || len(r.Skipped) != 1 || r.Skipped[0].Reason != NotInThisBuild || len(accountsOf(t, newer.store)) != 0 {
			t.Errorf("a newer part: %+v", r)
		}
	}) {
		return
	}

	if !t.Run("content nobody wrote well is read without a panic, each entry on its own, numbers as the phone writes them, names fit to show", func(t *testing.T) {
		accountsPartSeeds(t, func(c []byte) { checkAccountsPart(t, c) })
		subscriptionsPartSeeds(t, func(c []byte) { checkSubscriptionsPart(t, c) })
		for _, c := range []string{`{"accounts":"none"}`, `{}`, `[]`} {
			here := newDevice(t)
			part := receiver(here.store, here.secrets, receiverOptions{})
			if _, err := part.Summary([]byte(c)); err == nil {
				t.Errorf("read %s", c)
			}
			if r := importAll(part, []byte(c)); len(r.Skipped) != 1 || r.Skipped[0].Reason != Failed || r.Skipped[0].Item.Kind != ItemPart {
				t.Errorf("%s: report %+v", c, r)
			}
		}
		many := phoneAccounts(nil, map[string]string{"imap": `{"host":"imap.example.org","port":993,"security":"ssl"}`}, map[string]string{"auth": `"kerberos"`},
			map[string]string{"calendarVia": `"carrier-pigeon"`}, map[string]string{"id": `{"raw":"not-a-uuid"}`},
			map[string]string{"smtp": `{"host":"smtp.example.org","port":65536,"security":"tls"}`}, map[string]string{"colorIndex": `"blue"`},
			map[string]string{"mailVia": `"jmap"`})
		here := newDevice(t)
		r := importAll(receiver(here.store, here.secrets, receiverOptions{}), many)
		if !reflect.DeepEqual(r.Added, []Item{accountItem("0@example.org"), accountItem("7@example.org")}) || len(r.Skipped) != 6 {
			t.Errorf("report %+v", r)
		}
		if held := accountsOf(t, here.store); len(held) != 2 || held[1].MailVia != model.MailViaJMAP {
			t.Errorf("held %+v", held)
		}
		if items, err := receiver(here.store, here.secrets, receiverOptions{}).Summary(many); err != nil || len(items) != 2 {
			t.Errorf("the preview lists %+v %v", items, err)
		}
		numbers := newDevice(t)
		read := phoneAccount(map[string]string{"imap": `{"host":"imap.example.org","port":993.0,"security":"tls"}`, "colorIndex": `3.0`, "sortOrder": `2e0`})
		if r := importAll(receiver(numbers.store, numbers.secrets, receiverOptions{}), read); len(r.Added) != 1 {
			t.Fatalf("report %+v", r)
		}
		if a := accountsOf(t, numbers.store)[0]; a.IMAP.Port != 993 || a.ColorIndex != 3 || a.SortOrder != 2 {
			t.Errorf("account %+v", a)
		}
		for _, fields := range []map[string]string{{"imap": `{"host":"imap.example.org","port":993.5,"security":"tls"}`}, {"colorIndex": `1e20`}, {"calDAV": `7`}} {
			fresh := newDevice(t)
			if r := importAll(receiver(fresh.store, fresh.secrets, receiverOptions{}), phoneAccount(fields)); !reflect.DeepEqual(r.Skipped, []Skip{{Item: accountItem("sam@example.org"), Reason: Failed}}) {
				t.Errorf("%v: report %+v", fields, r)
			}
		}
		long := strings.Repeat("a", 5_000) + "‮\u0007@example.org"
		quoted, _ := json.Marshal(long)
		named := newDevice(t)
		r = importAll(receiver(named.store, named.secrets, receiverOptions{}), []byte(`{"accounts":[{"account":{"email":`+string(quoted)+`}},7,{"account":{"email":"\u0007"}}]}`))
		if len(r.Skipped) != 3 || len(r.Skipped[0].Item.Label) > 320 || strings.ContainsAny(r.Skipped[0].Item.Label, "‮\u0007") || r.Skipped[1].Item.Label != "#2" {
			t.Errorf("skipped %+v", r.Skipped)
		}
		phone := newDevice(t)
		pr := importAll(receiver(phone.store, phone.secrets, receiverOptions{}), []byte(`{"accounts":[{"account":{"id":{"raw":"11111111-2222-3333-4444-555555555555"},
			"displayName":"Sam","email":"sam@example.org","user":"sam@example.org","colorIndex":1,"sortOrder":0,"signature":"",
			"imap":{"host":"imap.example.org","port":993,"security":"tls"},"smtp":{"host":"smtp.example.org","port":465,"security":"tls"},
			"auth":"password","provider":"own-server","calendarVia":"calDAV","contactsVia":"cardDAV"},"password":"the password","notifies":true}]}`))
		if !reflect.DeepEqual(pr.Added, []Item{accountItem("sam@example.org")}) || secretOf(t, phone.secrets, accounts.PasswordKey("11111111-2222-3333-4444-555555555555")) != "the password" {
			t.Errorf("the phone's own file: %+v", pr)
		}
		back, err := receiver(phone.store, phone.secrets, receiverOptions{}).Export(ctx)
		if err != nil || !strings.Contains(string(back), `"raw":"11111111-2222-3333-4444-555555555555"`) {
			t.Errorf("exported %s %v", back, err)
		}
	}) {
		return
	}

	if !t.Run("an own OAuth account carries no refresh token and asks to sign in again, a STARTTLS account is usable here, an unknown security is refused", func(t *testing.T) {
		d, sent := ownOAuthSender(t)
		file, err := receiver(d.store, d.secrets, receiverOptions{}).Export(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"own-refresh", "registered-here", "refreshToken"} {
			if strings.Contains(string(file), secret) {
				t.Errorf("the file carries %q", secret)
			}
		}
		here := newDevice(t)
		r := importAll(receiver(here.store, here.secrets, receiverOptions{}), file)
		jo := accountItem("jo@example.org")
		if !slices.Contains(r.Added, jo) || !reflect.DeepEqual(r.SignInAgain, []Item{jo}) {
			t.Fatalf("report %+v", r)
		}
		a := accountsOf(t, here.store)[0]
		if a.Auth != model.AuthOAuth || a.Provider != model.Standard || a.User != "jo" || a.OAuth == nil || a.OAuth.Issuer != sent.OAuth.Issuer || a.OAuth.ClientID != "" {
			t.Errorf("kept %+v", a)
		}
		service := &accounts.Service{Store: here.store, Secrets: here.secrets, Providers: accounts.NewRegistry(accounts.NewStandard(here.secrets, here.store))}
		if _, err := service.Credentials(ctx, a); !errors.Is(err, accounts.ErrNeedsSignIn) || !errors.Is(err, accounts.ErrNeverSignedIn) {
			t.Errorf("credentials: %v", err)
		}
		// A password account that came without its password has never had one here.
		bare := passwordAccount("bare@example.org")
		if _, err := service.Credentials(ctx, bare); !errors.Is(err, accounts.ErrNoPassword) || !errors.Is(err, accounts.ErrNoPasswordYet) {
			t.Errorf("credentials without a password: %v", err)
		}
		// One kept here for other servers is not one never had.
		must := func(err error) {
			if err != nil {
				t.Fatal(err)
			}
		}
		must(accounts.KeepSecret(here.secrets, accounts.PasswordKey(bare.ID), bare, model.NewSecret("secret")))
		bare.IMAP.Host = "imap.example.net"
		if _, err := service.Credentials(ctx, bare); !errors.Is(err, accounts.ErrNoPassword) || errors.Is(err, accounts.ErrNoPasswordYet) {
			t.Errorf("a password kept for other servers: %v", err)
		}

		tls := newDevice(t)
		if r := importAll(receiver(tls.store, tls.secrets, receiverOptions{}), phoneStartTLS(t)); len(r.Added) != 1 {
			t.Fatalf("report %+v", r)
		}
		for _, e := range []model.Endpoint{accountsOf(t, tls.store)[0].IMAP, accountsOf(t, tls.store)[0].SMTP} {
			if _, ok := accounts.Endpoint(e); !ok {
				t.Errorf("endpoint %+v is not one this daemon connects to", e)
			}
		}
		mine := newDevice(t)
		m := model.NewAccount(model.NewAccountID(), "sam@example.org", model.Endpoint{Host: "imap.example.org", Port: 143, Security: "starttls"},
			model.Endpoint{Host: "smtp.example.org", Port: 587, Security: "starttls"})
		mustSave(t, mine.store, m)
		for _, d := range receiver(mine.store, mine.secrets, receiverOptions{}).Differences(ctx, phoneStartTLS(t)) {
			if d.Kind == DifferenceServers {
				t.Errorf("a servers difference: %+v", d)
			}
		}
		written := newDevice(t)
		w := passwordAccount("pat@example.org")
		w.IMAP.Security, w.SMTP.Security, w.IMAP.Host, w.SMTP.Host = "starttls", "plain-loopback", "localhost", "localhost"
		mustSave(t, written.store, w)
		out, err := written.accountsPart().Export(ctx)
		if err != nil || !strings.Contains(string(out), `"security":"startTLS"`) || !strings.Contains(string(out), `"security":"plainLoopbackOnly"`) {
			t.Errorf("an export writes the phone's names: %s %v", out, err)
		}
		for _, security := range []string{"none", "starttls", "plain-loopback", "TLS"} {
			bad := newDevice(t)
			c := strings.ReplaceAll(string(phoneStartTLS(t)), `"security":"startTLS"`, `"security":"`+security+`"`)
			if r := importAll(receiver(bad.store, bad.secrets, receiverOptions{}), []byte(c)); len(r.Added) != 0 || len(accountsOf(t, bad.store)) != 0 {
				t.Errorf("%s: added %+v", security, r)
			}
		}
	}) {
		return
	}

	if !t.Run("calendar subscriptions move with their addresses, one already here is skipped, a key is a UUID in the file, one out of shape is skipped alone", func(t *testing.T) {
		pass := passphrase(t)
		file := makeFile(t, sender(t).exchange(), pass)
		here := newDevice(t)
		r := restore(here.exchange(), previewFile(t, here.exchange(), file, pass), nil)
		held := subscriptionsOf(t, here)
		if !slices.Contains(r.Added, calendarItem("Holidays")) || len(held) != 1 || held[0].Host != "cal.example.org" || held[0].Calendar.Color != 0x2E9E6B ||
			secretOf(t, here.secrets, calendar.SubscriptionKey(held[0].Key)) != holidaysAddress {
			t.Fatalf("report %+v, held %+v", r, held)
		}
		again := restore(here.exchange(), previewFile(t, here.exchange(), file, pass), nil)
		if len(again.Added) != 0 || len(again.Skipped) == 0 || len(subscriptionsOf(t, here)) != 1 {
			t.Errorf("a second restore: %+v", again)
		}
		for _, sk := range again.Skipped {
			if sk.Reason != AlreadyHere {
				t.Errorf("skip %+v", sk)
			}
		}

		var doc struct {
			Calendars []struct {
				Key string `json:"key"`
			} `json:"calendars"`
		}
		c := holidaysContent(t)
		if err := json.Unmarshal(c, &doc); err != nil || len(doc.Calendars) != 1 || doc.Calendars[0].Key != "6F1D3C0E-8B2A-4D7E-9A51-2C4B7E0F1A33" {
			t.Fatalf("%s %v", c, err)
		}
		phone := []byte(`{"calendars":[{"key":"6f1d3c0e-8b2a-4d7e-9a51-2c4b7e0f1a33","name":"Holidays","color":3368601,"address":"webcal://cal.example.org/s3cret/holidays.ics"}]}`)
		fresh := newDevice(t)
		if r := importAll(subscriptionsPart(fresh), phone); !reflect.DeepEqual(r.Added, []Item{calendarItem("Holidays")}) || subscriptionsOf(t, fresh)[0].Key != holidaysKey {
			t.Errorf("the phone's key: %+v", r)
		}
		same := newDevice(t)
		addSubscription(t, same, "00000000000040008000000000000001", "Mine", 0x112233, holidaysAddress)
		if r := importAll(subscriptionsPart(same), c); !reflect.DeepEqual(r.Skipped, []Skip{{Item: calendarItem("Holidays"), Reason: AlreadyHere}}) || len(subscriptionsOf(t, same)) != 1 {
			t.Errorf("the same address: %+v", r)
		}
		for _, address := range []string{"http://cal.example.org/x.ics", "not an address", "https:///nohost.ics"} {
			body, _ := json.Marshal(map[string]any{"calendars": []map[string]any{{"key": "6f1d3c0e-8b2a-4d7e-9a51-2c4b7e0f1a33", "name": "Bad", "color": 1, "address": address}}})
			bad := newDevice(t)
			if r := importAll(subscriptionsPart(bad), body); !reflect.DeepEqual(r.Skipped, []Skip{{Item: calendarItem("Bad"), Reason: Failed}}) || len(subscriptionsOf(t, bad)) != 0 {
				t.Errorf("%.40s: %+v", address, r)
			}
		}
		odd := newDevice(t)
		r = importAll(subscriptionsPart(odd), []byte(`{"calendars":[
			{"key":"6f1d3c0e-8b2a-4d7e-9a51-2c4b7e0f1a33","name":"Holidays","color":1,"address":"https://cal.example.org/h.ics"},
			{"key":"not-a-uuid","name":"Bad key","color":1,"address":"https://cal.example.org/b.ics"},
			{"key":"6f1d3c0e-8b2a-4d7e-9a51-2c4b7e0f1a35","name":"Blue","color":"blue","address":"https://cal.example.org/c.ics"}, 7]}`))
		if !reflect.DeepEqual(r.Added, []Item{calendarItem("Holidays")}) || len(r.Skipped) != 3 || r.Skipped[2].Item.Label != "#4" {
			t.Errorf("report %+v", r)
		}
	}) {
		return
	}

	if !t.Run("parts this build does not know are listed, not moved; a part that cannot be read stops no other; accounts come first; a corrupt file restores nothing", func(t *testing.T) {
		pass := passphrase(t)
		file := makeFile(t, sender(t).exchange(futurePart{}), pass)
		here := newDevice(t)
		preview := previewFile(t, here.exchange(), file, pass)
		if !reflect.DeepEqual(preview.NotInThisBuild, []string{"Future things"}) || !reflect.DeepEqual(partNames(preview), []string{"accounts", "subscriptions"}) {
			t.Errorf("preview %+v", preview)
		}
		r := restore(here.exchange(), preview, nil)
		if !reflect.DeepEqual(r.Skipped, []Skip{{Item: Item{Kind: ItemPart, Label: "Future things"}, Reason: NotInThisBuild}}) || len(accountsOf(t, here.store)) != 1 || len(subscriptionsOf(t, here)) != 1 {
			t.Errorf("report %+v", r)
		}
		b := exportBundle(t, sender(t).exchange())
		b.Parts["settings"] = adapter.Part{Version: 1, Title: "Settings", Content: []byte(`{"values":{"focusedInbox":true}}`)}
		retired := newDevice(t)
		pv := retired.exchange().Preview(ctx, b)
		for _, sk := range restore(retired.exchange(), pv, nil).Skipped {
			if sk.Item.Kind == ItemPart {
				t.Errorf("a retired part was named: %+v", sk)
			}
		}
		if len(pv.NotInThisBuild) != 0 || len(pv.Unreadable) != 0 {
			t.Errorf("preview %+v", pv)
		}

		bundle, items, err := sender(t).exchange(futurePart{}).ExportBundle(ctx)
		if err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for name := range bundle.Parts {
			names = append(names, name)
		}
		slices.Sort(names)
		if !reflect.DeepEqual(names, []string{"accounts", "future", "subscriptions"}) || bundle.Device != "Test phone" || bundle.Version != adapter.BundleVersion ||
			!slices.Contains(items, accountItem("pat@example.org")) || !slices.Contains(items, calendarItem("Holidays")) {
			t.Errorf("bundle %+v items %+v", bundle, items)
		}
		opened, err := adapter.ReadBundle(file, pass)
		if err != nil {
			t.Fatal(err)
		}
		if a, f := here.exchange().Preview(ctx, opened), previewFile(t, here.exchange(), file, pass); !reflect.DeepEqual(a, f) {
			t.Errorf("a bundle's preview is not its file's")
		}

		unreadable := makeFile(t, sender(t).exchange(renamedPart{Part: futurePart{}, name: "broken"}), pass)
		e := newDevice(t)
		ex := e.exchange(brokenPart{t: t})
		up := previewFile(t, ex, unreadable, pass)
		if !reflect.DeepEqual(up.Unreadable, []string{"Broken things"}) || !reflect.DeepEqual(partNames(up), []string{"accounts", "subscriptions"}) {
			t.Errorf("preview %+v", up)
		}
		if r := restore(ex, up, nil); !reflect.DeepEqual(r.Skipped, []Skip{{Item: Item{Kind: ItemPart, Label: "Broken things"}, Reason: Failed}}) || len(accountsOf(t, e.store)) != 1 {
			t.Errorf("report %+v", r)
		}
		odd := makeFile(t, sender(t).exchange(renamedPart{Part: futurePart{}, name: "odd‮"}), pass)
		o := newDevice(t)
		op := previewFile(t, o.exchange(), odd, pass)
		if !reflect.DeepEqual(op.NotInThisBuild, []string{""}) {
			t.Errorf("a part with nothing fit to show: %+v", op.NotInThisBuild)
		}

		log := &orderLog{}
		reg := &Registry{}
		for _, name := range []string{"b", "accounts", "a"} {
			reg.Register(recordingPart{name: name, log: log})
		}
		ordered := &Exchange{Parts: reg, Device: "Test phone", Parameters: quick}
		restore(ordered, previewFile(t, ordered, makeFile(t, ordered, pass), pass), nil)
		if !reflect.DeepEqual(log.names, []string{"accounts", "a", "b"}) {
			t.Errorf("order %v", log.names)
		}

		corrupt := newDevice(t)
		bad := slices.Clone(file)
		bad[len(bad)/2] ^= 0x01
		if _, err := corrupt.exchange().PreviewFile(ctx, bad, pass); err == nil || len(accountsOf(t, corrupt.store)) != 0 || len(subscriptionsOf(t, corrupt)) != 0 {
			t.Errorf("a corrupt file opened: %v", err)
		}
	}) {
		return
	}

	if !t.Run("an account here without its secret gets it filled in, one with it is left, a token for another client or an address under another id is not filled", func(t *testing.T) {
		here := newDevice(t)
		chosen := s.password
		chosen.DisplayName = "Chosen here"
		mustSave(t, here.store, chosen)
		mustSave(t, here.store, s.oauth)
		r := importAll(receiver(here.store, here.secrets, receiverOptions{}), content)
		if len(r.Restored) != 2 || len(r.Added) != 0 || len(r.Skipped) != 0 || secretOf(t, here.secrets, accounts.PasswordKey(s.password.ID)) != "hunter2" ||
			secretOf(t, here.secrets, accounts.RefreshKey(s.oauth.ID)) != "refresh-1" {
			t.Errorf("report %+v", r)
		}
		for _, a := range accountsOf(t, here.store) {
			if a.ID == s.password.ID && a.DisplayName != "Chosen here" {
				t.Errorf("name %q", a.DisplayName)
			}
		}
		own := newDevice(t)
		mustSave(t, own.store, s.password)
		mustSet(t, own.secrets, accounts.PasswordKey(s.password.ID), "chosen here")
		r = importAll(receiver(own.store, own.secrets, receiverOptions{}), content)
		if len(r.Restored) != 0 || !containsSkip(r, Skip{Item: accountItem("pat@example.org"), Reason: AlreadyHere}) || secretOf(t, own.secrets, accounts.PasswordKey(s.password.ID)) != "chosen here" {
			t.Errorf("a secret here: %+v", r)
		}
		token := newDevice(t)
		mustSave(t, token.store, s.oauth)
		r = importAll(receiver(token.store, token.secrets, receiverOptions{clientID: "client-b"}), content)
		if len(r.Restored) != 0 || secretOf(t, token.secrets, accounts.RefreshKey(s.oauth.ID)) != "" {
			t.Errorf("a token for another client: %+v", r)
		}
		other := newDevice(t)
		mine := passwordAccount("pat@example.org")
		mustSave(t, other.store, mine)
		r = importAll(receiver(other.store, other.secrets, receiverOptions{}), content)
		if len(r.Restored) != 0 || secretOf(t, other.secrets, accounts.PasswordKey(mine.ID)) != "" {
			t.Errorf("an address under another id: %+v", r)
		}

		pass := passphrase(t)
		original := sender(t)
		file := makeFile(t, original.exchange(), pass)
		restored := newDevice(t)
		for _, a := range accountsOf(t, original.store) {
			mustSave(t, restored.store, a)
		}
		for _, sub := range subscriptionsOf(t, original) {
			addSubscription(t, restored, sub.Key, "Renamed here", sub.Calendar.Color, "")
		}
		rr := restore(restored.exchange(), previewFile(t, restored.exchange(), file, pass), nil)
		if len(rr.Added) != 0 || len(rr.Restored) != 2 || secretOf(t, restored.secrets, accounts.PasswordKey(accountsOf(t, restored.store)[0].ID)) != "hunter2" ||
			secretOf(t, restored.secrets, calendar.SubscriptionKey(subscriptionsOf(t, restored)[0].Key)) != holidaysAddress {
			t.Errorf("a device with rows and no secrets: %+v", rr)
		}
		withAddress := newDevice(t)
		addSubscription(t, withAddress, holidaysKey, "Holidays", 0x2E9E6B, "https://cal.example.org/other.ics")
		if r := importAll(subscriptionsPart(withAddress), holidaysContent(t)); len(r.Restored) != 0 || len(r.Skipped) != 1 || r.Skipped[0].Reason != AlreadyHere ||
			secretOf(t, withAddress.secrets, calendar.SubscriptionKey(holidaysKey)) != "https://cal.example.org/other.ics" {
			t.Errorf("a calendar here with its address: %+v", r)
		}
		locked := &fake.Secrets{Err: errors.New("locked")}
		list := newDevice(t)
		mustSave(t, list.store, passwordAccount("pat@example.org"))
		if got := NewAccountsPart(AccountsConfig{Store: list.store, Secrets: locked, Providers: providers(false, "")}).Items(ctx); !reflect.DeepEqual(got, []Item{accountItem("pat@example.org")}) {
			t.Errorf("accounts listed without the secret store: %+v", got)
		}
		if _, err := NewAccountsPart(AccountsConfig{Store: list.store, Secrets: locked, Providers: providers(false, "")}).Export(ctx); !errors.Is(err, adapter.ErrUnavailable) {
			t.Errorf("export %v", err)
		}
		e := sender(t).exchange()
		_, carried, err := e.Export(ctx, passphrase(t))
		if err != nil || !reflect.DeepEqual(e.Items(ctx), carried) || len(carried) != 2 {
			t.Errorf("items %+v, carried %+v", e.Items(ctx), carried)
		}
	}) {
		return
	}
}
