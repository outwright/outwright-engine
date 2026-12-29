// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
)

// Where the other device's setup differs from this one, each difference is asked once, the
// answer is remembered until either side changes, and nothing is added when the run is cancelled.
func TestExchangeAsksAndRemembers(t *testing.T) {
	ctx := context.Background()
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	pat := "password:pat@example.org"

	if !t.Run("a different password is a difference, a missing one is filled in, the same one or a token another client made is none", func(t *testing.T) {
		here := newDevice(t)
		mustSave(t, here.store, s.password)
		mustSave(t, here.store, s.oauth)
		mustSet(t, here.secrets, accounts.PasswordKey(s.password.ID), "chosen here")
		mustSet(t, here.secrets, accounts.RefreshKey(s.oauth.ID), "refresh-1")
		ds := receiver(here.store, here.secrets, receiverOptions{}).Differences(ctx, content)
		if len(ds) != 1 || ds[0].Kind != DifferenceAccountSecret || ds[0].Label != "pat@example.org" || ds[0].ID != pat || ds[0].Here != "" || ds[0].There != "" {
			t.Fatalf("differences %+v", ds)
		}
		for _, text := range []string{fmt.Sprint(ds), fmt.Sprintf("%+v", ds), fmt.Sprintf("%#v", ds)} {
			if strings.Contains(text, "hunter2") || strings.Contains(text, "chosen here") {
				t.Errorf("a secret in %s", text)
			}
		}
		other := newAccountsSender(t)
		for _, c := range []struct {
			password string
			want     bool
		}{{"hunter2", false}, {"hunter3", true}} {
			d := newDevice(t)
			mustSave(t, d.store, other.password)
			mustSet(t, d.secrets, accounts.PasswordKey(other.password.ID), c.password)
			if got := len(receiver(d.store, d.secrets, receiverOptions{}).Differences(ctx, other.content(t, "client-a"))) > 0; got != c.want {
				t.Errorf("%s: a difference is %v", c.password, got)
			}
		}
		same := newDevice(t)
		mustSave(t, same.store, s.password)
		part := receiver(same.store, same.secrets, receiverOptions{})
		if len(part.Differences(ctx, content)) != 0 {
			t.Error("a missing password is a difference")
		}
		if r := importAll(part, content); !slices.Contains(r.Restored, accountItem("pat@example.org")) || secretOf(t, same.secrets, accounts.PasswordKey(s.password.ID)) != "hunter2" {
			t.Errorf("a missing password was not filled in: %+v", r)
		}
		for name, o := range map[string]receiverOptions{"another client": {clientID: "client-b"}, "no provider": {withoutCloud: true}} {
			d := newDevice(t)
			mustSave(t, d.store, s.oauth)
			mustSet(t, d.secrets, accounts.RefreshKey(s.oauth.ID), "refresh-here")
			p := receiver(d.store, d.secrets, o)
			if len(p.Differences(ctx, content)) != 0 {
				t.Errorf("%s: a difference", name)
			}
			importAll(p, content, "password:olle@example.org")
			if secretOf(t, d.secrets, accounts.RefreshKey(s.oauth.ID)) != "refresh-here" {
				t.Errorf("%s: the token here was replaced", name)
			}
		}
		twice := newAccountsSender(t)
		dup := passwordAccount("PAT@example.org")
		dup.User, dup.SortOrder = "pat@example.org", 9
		mustSave(t, twice.store, dup)
		mustSet(t, twice.secrets, accounts.PasswordKey(dup.ID), "hunter3")
		again := newDevice(t)
		mustSave(t, again.store, s.password)
		mustSet(t, again.secrets, accounts.PasswordKey(s.password.ID), "chosen here")
		if got := ids(receiver(again.store, again.secrets, receiverOptions{}).Differences(ctx, twice.content(t, "client-a"))); !reflect.DeepEqual(got, []string{pat}) {
			t.Errorf("an address twice in a file: %v", got)
		}
	}) {
		return
	}

	if !t.Run("a refused sign-in takes the file's refresh token, a working one with another token is no difference, the same address under another id may take the password", func(t *testing.T) {
		for _, refusal := range []error{accounts.ErrNeedsSignIn, imap.ErrAuthenticationFailed, &smtp.Error{Kind: smtp.KindAuthenticationFailed}, graph.ErrUnauthorized} {
			here := newDevice(t)
			mustSave(t, here.store, s.oauth)
			mustSet(t, here.secrets, accounts.RefreshKey(s.oauth.ID), "refresh-here")
			part := receiver(here.store, here.secrets, receiverOptions{lastError: fmt.Errorf("sync: %w", refusal)})
			ds := part.Differences(ctx, content)
			if !reflect.DeepEqual(ids(ds), []string{"password:olle@example.org"}) || ds[0].State != "" {
				t.Fatalf("%v: differences %+v", refusal, ds)
			}
			if r := importAll(part, content, "password:olle@example.org"); !reflect.DeepEqual(r.Replaced, []Item{accountItem("olle@example.org")}) || secretOf(t, here.secrets, accounts.RefreshKey(s.oauth.ID)) != "refresh-1" {
				t.Errorf("%v: report %+v", refusal, r)
			}
		}
		for _, lastError := range []error{nil, imap.ErrNet, errors.New("oauth: transport")} {
			here := newDevice(t)
			mustSave(t, here.store, s.oauth)
			mustSet(t, here.secrets, accounts.RefreshKey(s.oauth.ID), "refresh-rotated")
			part := receiver(here.store, here.secrets, receiverOptions{lastError: lastError})
			if len(part.Differences(ctx, content)) != 0 {
				t.Errorf("%v: a working sign-in is a difference", lastError)
			}
			if r := importAll(part, content, "password:olle@example.org"); len(r.Replaced) != 0 || secretOf(t, here.secrets, accounts.RefreshKey(s.oauth.ID)) != "refresh-rotated" {
				t.Errorf("%v: replaced %+v", lastError, r)
			}
		}
		here := newDevice(t)
		own := passwordAccount("Pat@Example.org")
		mustSave(t, here.store, own)
		mustSet(t, here.secrets, accounts.PasswordKey(own.ID), "chosen here")
		part := receiver(here.store, here.secrets, receiverOptions{})
		if got := ids(part.Differences(ctx, content)); !reflect.DeepEqual(got, []string{pat, "servers:pat@example.org"}) {
			t.Errorf("differences %v", got)
		}
		r := importAll(part, content, pat)
		if !reflect.DeepEqual(r.Replaced, []Item{accountItem("pat@example.org")}) || secretOf(t, here.secrets, accounts.PasswordKey(own.ID)) != "hunter2" {
			t.Errorf("report %+v", r)
		}
		refused := newDevice(t)
		mustSave(t, refused.store, s.password)
		mustSave(t, refused.store, s.oauth)
		mustSet(t, refused.secrets, accounts.PasswordKey(s.password.ID), "chosen here")
		mustSet(t, refused.secrets, accounts.RefreshKey(s.oauth.ID), "refresh-1")
		rr := importAll(receiver(refused.store, refusingSecrets{Secrets: refused.secrets, refused: accounts.PasswordKey(s.password.ID)}, receiverOptions{}), content, pat)
		if len(rr.Replaced) != 0 || !containsSkip(rr, Skip{Item: accountItem("pat@example.org"), Reason: Failed}) || rr.ChangedAnything() || secretOf(t, refused.secrets, accounts.PasswordKey(s.password.ID)) != "chosen here" {
			t.Errorf("a refused replacement: %+v", rr)
		}
	}) {
		return
	}

	if !t.Run("servers and signatures differ as the owner would say, the default signature in any language is none, and the daemon's default never moves", func(t *testing.T) {
		account := passwordAccount("pat@example.org")
		here := oneAccount(t, account, "hunter2")
		movedTo := movedAccount(account)
		file := exportPart(t, oneAccount(t, movedTo, "hunter2").accountsPart())
		ds := here.accountsPart().Differences(ctx, file)
		if len(ds) != 1 || ds[0].Kind != DifferenceServers || ds[0].ID != "servers:pat@example.org" || ds[0].Here == "" || ds[0].There == "" || ds[0].Here == ds[0].There || ds[0].State == "" {
			t.Errorf("a server difference: %+v", ds)
		}
		importAll(here.accountsPart(), file)
		if accountsOf(t, here.store)[0].IMAP != account.IMAP {
			t.Error("the kept servers were taken")
		}
		if r := importAll(here.accountsPart(), file, "servers:pat@example.org"); !reflect.DeepEqual(r.Replaced, []Item{accountItem("pat@example.org")}) {
			t.Errorf("report %+v", r)
		}
		want := account
		want.IMAP, want.SMTP, want.User = movedTo.IMAP, movedTo.SMTP, movedTo.User
		if got := accountsOf(t, here.store); !reflect.DeepEqual(got, []model.Account{want}) || secretOf(t, here.secrets, accounts.PasswordKey(account.ID)) != "hunter2" {
			t.Errorf("accounts %+v", got)
		}
		upper := account
		upper.ID, upper.IMAP.Host = model.NewAccountID(), "IMAP.Example.org"
		same := oneAccount(t, passwordAccount("pat@example.org"), "hunter2")
		if len(same.accountsPart().Differences(ctx, exportPart(t, oneAccount(t, upper, "hunter2").accountsPart()))) != 0 {
			t.Error("a host in another case is a difference")
		}
		cloudHere := oneAccount(t, setupAccount("olle@example.org", model.AuthOAuth, cloud), "")
		there := movedAccount(accountsOf(t, cloudHere.store)[0])
		there.Provider, there.Auth = model.Standard, model.AuthPassword
		for _, d := range cloudHere.accountsPart().Differences(ctx, exportPart(t, oneAccount(t, there, "hunter2").accountsPart())) {
			if d.Kind == DifferenceServers {
				t.Errorf("another provider's servers: %+v", d)
			}
		}
		bound := newDevice(t)
		importAll(bound.accountsPart(), exportPart(t, here.accountsPart()))
		if v, ok, err := accounts.ReadSecret(bound.secrets, accounts.PasswordKey(account.ID), want); err != nil || !ok || v.Reveal() != "hunter2" {
			t.Errorf("the account's servers: %v %v", ok, err)
		}
		elsewhere := want
		elsewhere.IMAP.Host = "imap.example.net"
		if _, ok, _ := accounts.ReadSecret(bound.secrets, accounts.PasswordKey(account.ID), elsewhere); ok {
			t.Error("a secret given to other servers")
		}
		copied := newDevice(t)
		mustSave(t, copied.store, elsewhere)
		if err := accounts.KeepSecret(copied.secrets, accounts.PasswordKey(account.ID), want, model.NewSecret("hunter2")); err != nil {
			t.Fatal(err)
		}
		if secretOf(t, newDeviceWith(t, exportPart(t, copied.accountsPart())), accounts.PasswordKey(account.ID)) != "" {
			t.Error("a secret exported for other servers")
		}

		content, h := pair(t, "Pat at work", "Pat on the phone")
		sd := h.part().Differences(ctx, content)
		if len(sd) != 1 || sd[0].Kind != DifferenceSignature || sd[0].ID != "signature:pat@example.org" || sd[0].Here != "Pat on the phone" || sd[0].There != "Pat at work" {
			t.Fatalf("signature differences %+v", sd)
		}
		importAll(h.part(), content)
		if h.signature(t) != "Pat on the phone" {
			t.Error("a kept signature changed")
		}
		if r := importAll(h.part(), content, "signature:pat@example.org"); h.signature(t) != "Pat at work" || !reflect.DeepEqual(r.Replaced, []Item{accountItem("pat@example.org")}) {
			t.Errorf("a taken signature: %q %+v", h.signature(t), r)
		}
		handwritten, there2 := pair(t, "Pat at work", swedishDefault)
		if len(there2.part().Differences(ctx, handwritten)) != 0 {
			t.Error("handwritten there and the default here asks")
		}
		importAll(there2.part(), handwritten)
		if there2.signature(t) != "Pat at work" {
			t.Errorf("signature %q", there2.signature(t))
		}
		for _, mine := range []string{"Pat on the phone", ""} {
			c, d := pair(t, englishDefault, mine)
			importAll(d.part(), c)
			if len(d.part().Differences(ctx, c)) != 0 || d.signature(t) != mine {
				t.Errorf("the default there changed %q to %q", mine, d.signature(t))
			}
		}
		if c, d := pair(t, "Pat", ""); len(d.part().Differences(ctx, c)) != 1 {
			t.Error("an empty signature is not handwritten")
		}
		if c, d := pair(t, englishDefault, swedishDefault); len(d.part().Differences(ctx, c)) != 0 {
			t.Error("the default in another language is a difference")
		}
		first := newSigned(t, "Pat", "chosen here", swedishRule)
		a1 := first.part().Differences(ctx, exportPart(t, newSigned(t, "Pat", "hunter2", swedishRule).part()))
		a2 := first.part().Differences(ctx, exportPart(t, newSigned(t, "Pat", "hunter2", swedishRule).part()))
		a3 := first.part().Differences(ctx, exportPart(t, newSigned(t, "Pat", "hunter3", swedishRule).part()))
		if len(a1) != 1 || a1[0].State != a2[0].State || a1[0].State == a3[0].State || strings.Contains(a1[0].State, "hunter2") {
			t.Errorf("the state does not follow the two sides: %+v %+v %+v", a1, a2, a3)
		}

		const macDefault = "Sent from my Mac, with Outwright"
		daemon := NewSignatureRule(func() string { return macDefault })
		mac := exportPart(t, newSigned(t, macDefault, "hunter2", daemon).part())
		if strings.Contains(string(mac), macDefault) {
			t.Errorf("the daemon's default went into the file: %s", mac)
		}
		phone := newSigned(t, "Pat on the phone", "hunter2", swedishRule)
		importAll(phone.part(), mac)
		if len(phone.part().Differences(ctx, mac)) != 0 || phone.signature(t) != "Pat on the phone" {
			t.Errorf("the phone's signature became %q", phone.signature(t))
		}
		for _, theirs := range []string{englishDefault, swedishDefault, " " + englishDefault + "\n"} {
			fromPhone := exportPart(t, newSigned(t, theirs, "hunter2", swedishRule).part())
			mine := newSigned(t, macDefault, "hunter2", daemon)
			importAll(mine.part(), fromPhone)
			empty := newDevice(t)
			importAll(emptyDevicePart(t, empty, daemon), fromPhone)
			if mine.signature(t) != macDefault || accountsOf(t, empty.store)[0].Signature != macDefault {
				t.Errorf("%q: the daemon's default became %q or %q", theirs, mine.signature(t), accountsOf(t, empty.store)[0].Signature)
			}
		}
		for _, sig := range []string{"Sent from Outwright for agents on macOS", "Skickat från Outwright för agenter på macOS", "Sent from Outwright for macOS", englishDefault, swedishDefault} {
			if !NewSignatureRule(func() string { return "" }).IsDefault(sig) {
				t.Errorf("%q is not a default", sig)
			}
		}
		if NewSignatureRule(func() string { return "" }).IsDefault("Sent from my desk") {
			t.Error("an owner's signature is a default")
		}
		for _, c := range []struct {
			there, here string
			want        string
		}{{englishDefault, "", swedishDefault}, {"Pat, Example Org", "", "Pat, Example Org"}} {
			content := exportPart(t, newSigned(t, c.there, "hunter2", swedishRule).part())
			empty := newDevice(t)
			importAll(emptyDevicePart(t, empty, swedishRule), content)
			if got := accountsOf(t, empty.store)[0].Signature; got != c.want {
				t.Errorf("a new account with %q has %q", c.there, got)
			}
		}
		own := newDevice(t)
		importAll(emptyDevicePart(t, own, NewSignatureRule(func() string { return "" })), phoneStartTLS(t))
		got := accountsOf(t, own.store)[0]
		back := exportPart(t, emptyDevicePart(t, own, NewSignatureRule(func() string { return "" })))
		if got.Signature != "" || !got.SignatureIsDefault || !strings.Contains(string(back), `"signature":"`+PhoneDefaultSignature+`"`) {
			t.Errorf("the phone's default: %q, %v, %s", got.Signature, got.SignatureIsDefault, back)
		}
		failed := newDevice(t)
		fa := passwordAccount("pat@example.org")
		fa.Signature = swedishDefault
		mustSave(t, failed.store, fa)
		mustSet(t, failed.secrets, accounts.PasswordKey(fa.ID), "chosen here")
		part := NewAccountsPart(AccountsConfig{Store: failed.store, Secrets: refusingSecrets{Secrets: failed.secrets, refused: accounts.PasswordKey(fa.ID)}, Providers: providers(false, ""), Signatures: swedishRule})
		atWork := exportPart(t, newSigned(t, "Pat at work", "hunter2", swedishRule).part())
		if r := importAll(part, atWork, pat); !reflect.DeepEqual(r.Skipped, []Skip{{Item: accountItem("pat@example.org"), Reason: Failed}}) || len(r.Replaced) != 0 {
			t.Errorf("a failed secret with a taken signature: %+v", r)
		}
	}) {
		return
	}

	if !t.Run("a run asks each difference and keeps each answer, a second run asks only the list, and either side changing asks again", func(t *testing.T) {
		original := sender(t)
		b := exportBundle(t, original.exchange())
		d := deviceWithAnotherPassword(t, original)
		asker := &scripted{useOther: map[string]bool{"signature:pat@example.org": true}}
		r, err := d.exchange().Run(ctx, b, asker)
		if err != nil {
			t.Fatal(err)
		}
		if len(asker.asked) != 3 || asker.asked[0].Kind != QuestionList || asker.asked[0].Title.English != "Import" || asker.asked[0].Title.Swedish != "Läs in" {
			t.Fatalf("asked %+v", asker.asked)
		}
		password, signature := asker.asked[1], asker.asked[2]
		if password.Kind != QuestionAccountSecret || password.Account != "pat@example.org" || password.Use.English != "Use it" || password.Keep.Swedish != "Behåll den här enhetens" ||
			signature.Kind != QuestionSignature || signature.Here != "Signed here" || signature.There != "-- \nOwner" {
			t.Errorf("questions %+v %+v", password, signature)
		}
		for _, q := range asker.asked {
			if text := fmt.Sprintf("%+v", q); strings.Contains(text, "hunter2") || strings.Contains(text, "chosen here") {
				t.Errorf("a secret in %s", text)
			}
		}
		a := accountsOf(t, d.store)[0]
		if secretOf(t, d.secrets, accounts.PasswordKey(a.ID)) != "chosen here" || a.Signature != "-- \nOwner" || !reflect.DeepEqual(r.Replaced, []Item{accountItem("pat@example.org")}) {
			t.Errorf("the answers were not kept: %+v", r)
		}
		again := &scripted{}
		if _, err := d.exchange().Run(ctx, b, again); err != nil || len(again.asked) != 1 || again.asked[0].Kind != QuestionList {
			t.Errorf("asked again %+v %v", again.asked, err)
		}

		original = sender(t)
		b = exportBundle(t, original.exchange())
		d = deviceWithAnotherPassword(t, original)
		first := d.exchange().Preview(ctx, b)
		if len(first.Differences) != 2 {
			t.Fatalf("differences %+v", first.Differences)
		}
		restore(d.exchange(), first, nil)
		if ds := d.exchange().Preview(ctx, b).Differences; len(ds) != 0 {
			t.Errorf("a kept answer, still asked: %v", ids(ds))
		}
		a = accountsOf(t, d.store)[0]
		mustSet(t, d.secrets, accounts.PasswordKey(a.ID), "changed here")
		if got := ids(d.exchange().Preview(ctx, b).Differences); !reflect.DeepEqual(got, []string{pat}) {
			t.Errorf("after this side's password: %v", got)
		}
		restore(d.exchange(), d.exchange().Preview(ctx, b), nil)
		a.Signature = "Signed here, again"
		mustSave(t, d.store, a)
		if got := ids(d.exchange().Preview(ctx, b).Differences); !reflect.DeepEqual(got, []string{"signature:pat@example.org"}) {
			t.Errorf("after this side's signature: %v", got)
		}
		restore(d.exchange(), d.exchange().Preview(ctx, b), nil)
		there := accountsOf(t, original.store)[0]
		there.IMAP.Host = "imap.new.example.org"
		mustSave(t, original.store, there)
		changed := exportBundle(t, original.exchange())
		if got := ids(d.exchange().Preview(ctx, changed).Differences); !reflect.DeepEqual(got, []string{"servers:pat@example.org"}) {
			t.Errorf("after the other side's servers: %v", got)
		}
		restore(d.exchange(), d.exchange().Preview(ctx, changed), nil)
		for range 2 {
			if ds := d.exchange().Preview(ctx, changed).Differences; len(ds) != 0 {
				t.Errorf("unchanged, asked: %v", ids(ds))
			}
		}

		replaced := sender(t)
		rb := exportBundle(t, replaced.exchange())
		rd := deviceWithAnotherPassword(t, replaced)
		rp := rd.exchange().Preview(ctx, rb)
		restore(rd.exchange(), rp, rp.Differences[:1])
		mustSet(t, rd.secrets, accounts.PasswordKey(accountsOf(t, rd.store)[0].ID), "changed here")
		if got := ids(rd.exchange().Preview(ctx, rb).Differences); !reflect.DeepEqual(got, []string{pat}) {
			t.Errorf("a replaced answer is remembered: %v", got)
		}
		mustSet(t, rd.secrets, MemoryKey, "not json")
		restore(rd.exchange(), rd.exchange().Preview(ctx, rb), nil)
		if secretOf(t, rd.secrets, MemoryKey) != "not json" {
			t.Error("an unreadable memory was overwritten")
		}
		kept := deviceWithAnotherPassword(t, replaced)
		before := accountsOf(t, kept.store)
		if r := restore(kept.exchange(), kept.exchange().Preview(ctx, rb), nil); len(r.Replaced) != 0 || !containsSkip(r, Skip{Item: accountItem("pat@example.org"), Reason: AlreadyHere}) ||
			!reflect.DeepEqual(accountsOf(t, kept.store), before) || secretOf(t, kept.secrets, accounts.PasswordKey(before[0].ID)) != "chosen here" {
			t.Errorf("keeping changed something: %+v", r)
		}
		taken := deviceWithAnotherPassword(t, replaced)
		tp := taken.exchange().Preview(ctx, rb)
		if got := ids(tp.Differences); !reflect.DeepEqual(got, []string{pat, "signature:pat@example.org"}) {
			t.Fatalf("differences %v", got)
		}
		if r := restore(taken.exchange(), tp, tp.Differences[:1]); !reflect.DeepEqual(r.Replaced, []Item{accountItem("pat@example.org")}) || !r.ChangedAnything() ||
			secretOf(t, taken.secrets, accounts.PasswordKey(accountsOf(t, taken.store)[0].ID)) != "hunter2" {
			t.Errorf("replacing took more than the secret: %+v", r)
		}
	}) {
		return
	}

	if !t.Run("a left-off account is not added and is remembered, one here is left alone, an unasked difference is not remembered", func(t *testing.T) {
		original := sender(t)
		work := passwordAccount("work@example.org")
		mustSave(t, original.store, work)
		mustSet(t, original.secrets, accounts.PasswordKey(work.ID), "work")
		b := exportBundle(t, original.exchange())
		d := newDevice(t)
		first := d.exchange().Preview(ctx, b)
		if len(first.LeftOff) != 0 {
			t.Errorf("left off %v", first.LeftOff)
		}
		r := restore(d.exchange(), first, nil, "work@example.org")
		if got := emails(accountsOf(t, d.store)); !reflect.DeepEqual(got, []string{"pat@example.org"}) || !containsSkip(r, Skip{Item: accountItem("work@example.org"), Reason: LeftOff}) {
			t.Errorf("accounts %v, report %+v", got, r)
		}
		again := d.exchange().Preview(ctx, b)
		if !reflect.DeepEqual(again.LeftOff, []string{"work@example.org"}) {
			t.Errorf("left off %v", again.LeftOff)
		}
		restore(d.exchange(), again, nil)
		got := emails(accountsOf(t, d.store))
		slices.Sort(got)
		if !reflect.DeepEqual(got, []string{"pat@example.org", "work@example.org"}) || len(d.exchange().Preview(ctx, b).LeftOff) != 0 {
			t.Errorf("accounts %v", got)
		}

		o := sender(t)
		ob := exportBundle(t, o.exchange())
		mine := deviceWithAnotherPassword(t, o)
		preview := mine.exchange().Preview(ctx, ob)
		rr := restore(mine.exchange(), preview, preview.Differences, "pat@example.org")
		a := accountsOf(t, mine.store)[0]
		if secretOf(t, mine.secrets, accounts.PasswordKey(a.ID)) != "chosen here" || a.Signature != "Signed here" || len(rr.Replaced) != 0 {
			t.Errorf("an account left off here was changed: %+v", rr)
		}
		if got := ids(mine.exchange().Preview(ctx, ob).Differences); !reflect.DeepEqual(got, []string{pat, "signature:pat@example.org"}) {
			t.Errorf("an unasked difference was remembered: %v", got)
		}
		asker := &scripted{leaveOff: []string{"PAT@example.org"}, useOther: map[string]bool{pat: true}}
		lr, err := mine.exchange().Run(ctx, ob, asker)
		if err != nil || len(asker.asked) != 1 || !containsSkip(lr, Skip{Item: accountItem("pat@example.org"), Reason: LeftOff}) {
			t.Errorf("asked %+v, report %+v, %v", asker.asked, lr, err)
		}
		next := &scripted{leaveOff: []string{"pat@example.org"}}
		_, _ = mine.exchange().Run(ctx, ob, next)
		if !reflect.DeepEqual(next.asked[0].LeftOff, []string{"pat@example.org"}) {
			t.Errorf("the list %+v", next.asked[0])
		}
		moving := &scripted{}
		other := deviceWithAnotherPassword(t, o)
		if _, err := other.exchange().RunMove(ctx, ob, moving); err != nil || moving.asked[0].Title.English != "Bring here" || moving.asked[0].Title.Swedish != "Hämta hit" ||
			moving.asked[1].Text.English != "The password for pat@example.org is different on your other device. Use it here?" {
			t.Errorf("a move asks about the other device: %+v %v", moving.asked, err)
		}
	}) {
		return
	}

	if !t.Run("a cancelled run adds nothing, also at its last answer; a run without accounts still asks; the list says where and when it was made", func(t *testing.T) {
		original := sender(t)
		w := passwordAccount("work@example.org")
		mustSave(t, original.store, w)
		mustSet(t, original.secrets, accounts.PasswordKey(w.ID), "work")
		b := exportBundle(t, original.exchange())
		d := deviceWithAnotherPassword(t, original)
		before := accountsOf(t, d.store)
		cancelled, cancel := context.WithCancel(ctx)
		asker := &scripted{block: true, failAfter: 1, t: t}
		done := make(chan error, 1)
		go func() { _, err := d.exchange().Run(cancelled, b, asker); done <- err }()
		wait.Until(t, "the second question", func() bool { return asker.count() == 2 })
		cancel()
		if err := wait.Recv(t, "the run's end", done); !errors.Is(err, context.Canceled) {
			t.Errorf("run ended with %v", err)
		}
		if !reflect.DeepEqual(accountsOf(t, d.store), before) || len(subscriptionsOf(t, d)) != 0 || secretOf(t, d.secrets, MemoryKey) != "" {
			t.Error("a cancelled run added or remembered something")
		}
		late, stop := context.WithCancel(ctx)
		last := &lateAsker{cancel: stop, last: 3}
		e := deviceWithAnotherPassword(t, original)
		if _, err := e.exchange().Run(late, exportBundle(t, sender(t).exchange()), last); !errors.Is(err, context.Canceled) || len(subscriptionsOf(t, e)) != 0 {
			t.Errorf("run ended with %v", err)
		}
		bare := newDevice(t)
		addSubscription(t, bare, "6f1d3c0e8b2a4d7e9a512c4b7e0f1a33", "Holidays", 0x2E9E6B, holidaysAddress)
		none := newDevice(t)
		asked := &scripted{}
		if _, err := none.exchange().Run(ctx, exportBundle(t, bare.exchange()), asked); err != nil || len(asked.asked) != 1 || asked.asked[0].Kind != QuestionList || !slices.Contains(asked.asked[0].Items, calendarItem("Holidays")) {
			t.Errorf("asked %+v %v", asked.asked, err)
		}

		mixed := exportBundle(t, sender(t).exchange(futurePart{}, recordingPart{name: "broken", log: &orderLog{}}))
		listed := &scripted{}
		if _, err := newDevice(t).exchange(brokenPart{t: t}).Run(ctx, mixed, listed); err != nil {
			t.Fatal(err)
		}
		list := listed.asked[0]
		if list.Device != "Test phone" || list.Created == "" || !slices.Equal(list.NotInThisBuild, []string{"Future things"}) || !slices.Equal(list.Unreadable, []string{"Broken things"}) {
			t.Errorf("the list %+v", list)
		}
		saving, plain := passwordAccount("pat@example.org"), passwordAccount("bo@example.org")
		saving.SavesContactsToPhone = true
		o := newDevice(t)
		mustSave(t, o.store, saving)
		mustSave(t, o.store, plain)
		rep, err := newDevice(t).exchange().Run(ctx, exportBundle(t, o.exchange()), &scripted{})
		if err != nil || !slices.Equal(rep.SavesContactsToPhone, []Item{accountItem("pat@example.org")}) {
			t.Errorf("saving to the phone %+v %v", rep.SavesContactsToPhone, err)
		}
	}) {
		return
	}

	if !t.Run("the memory round trips through the secret store; a missing or unreadable one is empty", func(t *testing.T) {
		secrets := &fake.Secrets{}
		m := Memory{Kept: map[string]string{"accounts/password:pat@example.org": "abc"}, LeftOff: []string{"work@example.org"}}
		if err := m.Save(secrets); err != nil || !reflect.DeepEqual(LoadMemory(secrets), m) || !reflect.DeepEqual(secrets.Keys(), []string{MemoryKey}) {
			t.Errorf("loaded %+v %v", LoadMemory(secrets), err)
		}
		if !reflect.DeepEqual(LoadMemory(&fake.Secrets{}), Memory{}) {
			t.Error("a missing memory is not empty")
		}
		for _, held := range []string{"not json", `{"kept":{"a":1}}`, `{"leftOff":[` + strings.Repeat(`"a@example.org",`, maxMemoryEntries) + `"b@example.org"]}`} {
			bad := &fake.Secrets{}
			mustSet(t, bad, MemoryKey, held)
			if _, ok := storedMemory(bad); ok || !reflect.DeepEqual(LoadMemory(bad), Memory{}) {
				t.Errorf("%.20s: read as held", held)
			}
		}
		if _, ok := storedMemory(&fake.Secrets{Err: errors.New("locked")}); ok {
			t.Error("a locked store read as empty")
		}
		memorySeeds(t, func(held []byte) { checkMemory(t, held) })
	}) {
		return
	}
}
