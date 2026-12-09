// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// phoneAccounts is an accounts part with one account per entry, each the phone's own fields with
// the given ones (raw JSON) over them; the n-th has the address n@example.org and its own id.
func phoneAccounts(entries ...map[string]string) []byte {
	var accounts []string
	for n, fields := range entries {
		base := map[string]string{
			"id":          fmt.Sprintf(`{"raw":"11111111-2222-3333-4444-%012d"}`, n),
			"displayName": `"Sam"`, "email": strconv.Quote(fmt.Sprintf("%d@example.org", n)),
			"user": `"sam"`, "colorIndex": `1`, "sortOrder": strconv.Itoa(n), "signature": `""`,
			"imap": `{"host":"imap.example.org","port":993,"security":"tls"}`,
			"smtp": `{"host":"smtp.example.org","port":465,"security":"tls"}`,
		}
		for k, v := range fields {
			if v == "" {
				delete(base, k)
				continue
			}
			base[k] = v
		}
		var parts []string
		for k, v := range base {
			parts = append(parts, strconv.Quote(k)+":"+v)
		}
		accounts = append(accounts, `{"account":{`+strings.Join(parts, ",")+`},"password":"the password"}`)
	}
	return []byte(`{"accounts":[` + strings.Join(accounts, ",") + `]}`)
}

// #230: an account the part cannot read, or that carries a value this version does not know, is
// reported as skipped by its address, and every other account comes in.
func TestAnAccountThePartCannotTakeIsSkippedAndTheOthersComeIn(t *testing.T) {
	content := phoneAccounts(
		nil,
		map[string]string{"imap": `{"host":"imap.example.org","port":993,"security":"ssl"}`},
		map[string]string{"auth": `"kerberos"`},
		map[string]string{"calendarVia": `"carrier-pigeon"`},
		map[string]string{"contactsVia": `"carrier-pigeon"`},
		map[string]string{"mailVia": `"carrier-pigeon"`},
		map[string]string{"id": `{"raw":"not-a-uuid"}`},
		map[string]string{"smtp": `{"host":"smtp.example.org","port":65536,"security":"tls"}`},
		map[string]string{"colorIndex": `"blue"`},
		map[string]string{"auth": `7`},
		map[string]string{"signature": ""},
		map[string]string{"mailVia": `"jmap"`},
	)
	here := newDevice(t)
	r := importAll(receiver(here.store, here.secrets, receiverOptions{}), content)
	if !reflect.DeepEqual(r.Added, []Item{accountItem("0@example.org"), accountItem("11@example.org")}) {
		t.Errorf("added %+v", r.Added)
	}
	want := []Skip{}
	for n := 1; n <= 5; n++ {
		want = append(want, Skip{Item: accountItem(fmt.Sprintf("%d@example.org", n)), Reason: NotInThisBuild})
	}
	for n := 6; n <= 10; n++ {
		want = append(want, Skip{Item: accountItem(fmt.Sprintf("%d@example.org", n)), Reason: Failed})
	}
	if !reflect.DeepEqual(r.Skipped, want) {
		t.Errorf("skipped %+v\nwant %+v", r.Skipped, want)
	}
	held := accountsOf(t, here.store)
	if len(held) != 2 || held[1].MailVia != model.MailViaJMAP {
		t.Errorf("held %+v", held)
	}
}

// The preview lists the accounts the part can take, whatever else the part holds.
func TestThePreviewListsTheAccountsThePartCanTake(t *testing.T) {
	content := phoneAccounts(nil, map[string]string{"auth": `"kerberos"`}, map[string]string{"email": `7`})
	here := newDevice(t)
	items, err := receiver(here.store, here.secrets, receiverOptions{}).Summary(content)
	if err != nil || !reflect.DeepEqual(items, []Item{accountItem("0@example.org")}) {
		t.Errorf("summary %+v %v", items, err)
	}
}

// #230: a calendar the part cannot read is skipped by its name, and every other calendar comes in.
func TestACalendarThePartCannotReadIsSkippedAndTheOthersComeIn(t *testing.T) {
	content := []byte(`{"calendars":[
		{"key":"6f1d3c0e-8b2a-4d7e-9a51-2c4b7e0f1a33","name":"Holidays","color":1,"address":"https://cal.example.org/h.ics"},
		{"key":"not-a-uuid","name":"Bad key","color":1,"address":"https://cal.example.org/b.ics"},
		{"key":"6f1d3c0e-8b2a-4d7e-9a51-2c4b7e0f1a34","name":"No address","color":1},
		{"key":"6f1d3c0e-8b2a-4d7e-9a51-2c4b7e0f1a35","name":"Blue","color":"blue","address":"https://cal.example.org/c.ics"},
		7
	]}`)
	here := newDevice(t)
	r := importAll(subscriptionsPart(here), content)
	if !reflect.DeepEqual(r.Added, []Item{calendarItem("Holidays")}) {
		t.Errorf("added %+v", r.Added)
	}
	want := []Skip{{Item: calendarItem("Bad key"), Reason: Failed}, {Item: calendarItem("No address"), Reason: Failed},
		{Item: calendarItem("Blue"), Reason: Failed}, {Item: calendarItem("#5"), Reason: Failed}}
	if !reflect.DeepEqual(r.Skipped, want) {
		t.Errorf("skipped %+v", r.Skipped)
	}
	if items, err := subscriptionsPart(here).Summary(content); err != nil || len(items) != 1 {
		t.Errorf("summary %+v %v", items, err)
	}
}

// A skipped entry is named by its address or name as a person can read it: cut to 320 octets with
// no control or format character, and by its place in the part where it gives none.
func TestASkippedEntryIsNamedReadably(t *testing.T) {
	long := strings.Repeat("a", 5_000) + "‮\u0007@example.org"
	quoted, _ := json.Marshal(long)
	content := []byte(`{"accounts":[` + `{"account":{"email":` + string(quoted) + `}},7,{"account":{"email":"\u0007"}}]}`)
	here := newDevice(t)
	r := importAll(receiver(here.store, here.secrets, receiverOptions{}), content)
	if len(r.Skipped) != 3 {
		t.Fatalf("skipped %+v", r.Skipped)
	}
	first := r.Skipped[0].Item.Label
	if len(first) > 320 || strings.ContainsAny(first, "‮\u0007") || !strings.HasPrefix(first, "aaa") {
		t.Errorf("label of %d: %.40q", len(first), first)
	}
	if r.Skipped[1].Item.Label != "#2" || r.Skipped[2].Item.Label != "#3" {
		t.Errorf("labels %q, %q", r.Skipped[1].Item.Label, r.Skipped[2].Item.Label)
	}
	calendars := importAll(subscriptionsPart(here), []byte(`{"calendars":[null,{"name":"Bad\u0000","color":1}]}`))
	if len(calendars.Skipped) != 2 || calendars.Skipped[0].Item.Label != "#1" || calendars.Skipped[1].Item.Label != "Bad" {
		t.Errorf("calendars %+v", calendars.Skipped)
	}
}
