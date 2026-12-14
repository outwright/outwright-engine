// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/protocol"
)

// The owner's own values come unframed: a folder's, a calendar's and an address book's name, a
// message row's folder name, and every part of a setting. What a sender wrote stays framed.
func TestTheOwnersNamesComeUnframed(t *testing.T) {
	cs, d := openSession(t, map[string]protocol.Event{
		"accounts.list":  ok(twoAccounts),
		"mail.folders":   ok(`{"folders":[{"id":"f1","account":"a1","name":"Receipts","path":"Money/Receipts","kind":"other"}]}`),
		"calendar.list":  ok(`{"calendars":[{"id":"c1","account":"a1","name":"Family"}]}`),
		"contacts.books": ok(`{"books":[{"id":"b1","account":"a1","name":"Friends"}]}`),
		"mail.search": ok(`{"messages":[{"id":"m1","account":"a1","folder":"f1","folder_kind":"inbox","folder_name":"Inbox",` +
			`"subject":"Hello","from":{"name":"Bo","email":"bo@example.org"}}]}`),
	})
	d.snapshot = snapshotWith(`{"key":"focused","title":"Focused Inbox","group":"Mail","control":"toggle","value":true}`,
		`{"key":"default_signature","title":"Default signature","group":"Mail","control":"text","value":"Best, J"}`)
	out := text(call(t, cs, "overview", nil))
	for _, name := range []string{`"Receipts"`, `"Money/Receipts"`, `"Family"`, `"Friends"`} {
		if !strings.Contains(out, name) {
			t.Errorf("%s is framed or missing: %s", name, out)
		}
	}
	settings := text(call(t, cs, "overview", map[string]any{"part": "settings"}))
	for _, v := range []string{`"Focused Inbox"`, `"Best, J"`} {
		if !strings.Contains(settings, v) {
			t.Errorf("%s is framed or missing: %s", v, settings)
		}
	}
	var rows struct {
		Result struct {
			Messages []map[string]any `json:"messages"`
		} `json:"result"`
	}
	structured(t, call(t, cs, "find_mail", map[string]any{"query": "hello"}), &rows)
	if len(rows.Result.Messages) != 1 || rows.Result.Messages[0]["folder_name"] != "Inbox" {
		t.Fatalf("rows %+v", rows.Result.Messages)
	}
	unframe(t, rows.Result.Messages[0]["subject"].(string))
}

// An account is named by its address wherever an answer names it, and that address given back
// reaches the account; two accounts with one address keep their ids, which tell them apart.
func TestAnAccountIsNamedByItsAddress(t *testing.T) {
	cs, d := openSession(t, map[string]protocol.Event{
		"accounts.list": ok(twoAccounts),
		"mail.search":   ok(`{"messages":[{"id":"m1","account":"a2","subject":"Hello"}]}`),
	})
	var rows struct {
		Result struct {
			Messages []map[string]any `json:"messages"`
		} `json:"result"`
	}
	structured(t, call(t, cs, "find_mail", map[string]any{"query": "hello"}), &rows)
	if len(rows.Result.Messages) != 1 || rows.Result.Messages[0]["account"] != "me@example.net" {
		t.Fatalf("rows %+v", rows.Result.Messages)
	}
	call(t, cs, "overview", map[string]any{"part": "account", "account": "me@example.net"})
	call(t, cs, "overview", map[string]any{"part": "account", "account": "Work"})
	if g := d.sentTo("accounts.get"); len(g) != 2 || g[0].Params["id"] != "a2" || g[1].Params["id"] != "a1" {
		t.Errorf("get %v", g)
	}

	shared := `{"accounts":[{"id":"a1","name":"Work","address":"me@example.org"},{"id":"a2","name":"Graph","address":"me@example.org"}]}`
	cs, _ = openSession(t, map[string]protocol.Event{
		"accounts.list": ok(shared),
		"mail.search":   ok(`{"messages":[{"id":"m1","account":"a2","subject":"Hello"}]}`),
	})
	structured(t, call(t, cs, "find_mail", map[string]any{"query": "hello"}), &rows)
	if len(rows.Result.Messages) != 1 || rows.Result.Messages[0]["account"] != "a2" {
		t.Fatalf("shared address: rows %+v", rows.Result.Messages)
	}
}

// The overview gives each account once, with its folders, calendars and address books under it,
// none of them naming the account again.
func TestOverviewNestsByAccount(t *testing.T) {
	cs, _ := openSession(t, map[string]protocol.Event{
		"accounts.list": ok(twoAccounts),
		"mail.folders": ok(`{"folders":[{"id":"f1","account":"a1","name":"Inbox","path":"Inbox","kind":"inbox","unread":2},` +
			`{"id":"f2","account":"a2","name":"Receipts","path":"Receipts","kind":"other","unread":0}]}`),
		"calendar.list":  ok(`{"calendars":[{"id":"c1","account":"a2","name":"Family"}]}`),
		"contacts.books": ok(`{"books":[{"id":"b1","account":"a1","name":"Friends"}]}`),
	})
	var got struct {
		Result struct {
			Default  string `json:"default_account"`
			Accounts []struct {
				Address   string           `json:"address"`
				Folders   []map[string]any `json:"folders"`
				Calendars []map[string]any `json:"calendars"`
				Books     []map[string]any `json:"books"`
			} `json:"accounts"`
			Folders []any `json:"folders"`
		} `json:"result"`
	}
	structured(t, call(t, cs, "overview", nil), &got)
	r := got.Result
	if r.Default != "me@example.org" || len(r.Accounts) != 2 || len(r.Folders) != 0 {
		t.Fatalf("overview %+v", r)
	}
	work, home := r.Accounts[0], r.Accounts[1]
	if len(work.Folders) != 1 || len(work.Books) != 1 || len(work.Calendars) != 0 || len(home.Folders) != 1 || len(home.Calendars) != 1 {
		t.Fatalf("accounts %+v", r.Accounts)
	}
	for _, row := range [][]map[string]any{work.Folders, work.Books, home.Folders, home.Calendars} {
		if _, again := row[0]["account"]; again {
			t.Errorf("a row names its account again: %v", row[0])
		}
	}
	if _, plain := home.Folders[0]["kind"]; plain {
		t.Errorf("a folder of no kind of its own carries one: %v", home.Folders[0])
	}
	if _, same := work.Folders[0]["path"]; same {
		t.Errorf("a path that is the name is given again: %v", work.Folders[0])
	}
}

// The settings give every setting once, and each account only its own settings' values, keyed
// by the account's address.
func TestSettingsGiveEachAccountItsValuesOnly(t *testing.T) {
	cs, d := openSession(t, map[string]protocol.Event{"accounts.list": ok(twoAccounts)})
	d.snapshot = snapshotWith(`{"key":"focused","title":"Focused Inbox","group":"Mail","control":"toggle","value":true}`,
		`{"key":"signature.a1","account":"a1","title":"Signature","group":"Accounts","control":"text","value":"Work me"}`,
		`{"key":"signature.a2","account":"a2","title":"Signature","group":"Accounts","control":"text","value":"Home me"}`)
	var got struct {
		Result struct {
			Fields   []map[string]any `json:"fields"`
			Accounts []map[string]any `json:"accounts"`
		} `json:"result"`
	}
	structured(t, call(t, cs, "overview", map[string]any{"part": "settings"}), &got)
	r := got.Result
	if len(r.Fields) != 2 || len(r.Accounts) != 2 {
		t.Fatalf("settings %+v", r)
	}
	values := map[any]any{}
	for _, a := range r.Accounts {
		values[a["account"]] = a["signature"]
	}
	if values["me@example.org"] != "Work me" || values["me@example.net"] != "Home me" {
		t.Errorf("accounts %+v", r.Accounts)
	}
}

// What waits for a server is listed for the accounts something waits for, not for every one, and
// an account named by its address is asked about by its id.
func TestSyncListsOnlyTheAccountsSomethingWaitsFor(t *testing.T) {
	cs, d := openSession(t, map[string]protocol.Event{"accounts.list": ok(twoAccounts)})
	d.answer = func(next func(protocol.CommandRequest) protocol.Event) func(protocol.CommandRequest) protocol.Event {
		return func(req protocol.CommandRequest) protocol.Event {
			if req.Command == "calendar.pending" && req.Params["account"] == "a2" {
				return ok(`{"count":2}`)
			}
			return next(req)
		}
	}(d.answer)
	var got struct {
		Result struct {
			Calendar []map[string]any `json:"calendar_pending"`
			Contacts []map[string]any `json:"contacts_pending"`
		} `json:"result"`
	}
	structured(t, call(t, cs, "overview", map[string]any{"part": "sync"}), &got)
	if len(got.Result.Calendar) != 1 || got.Result.Calendar[0]["account"] != "me@example.net" || len(got.Result.Contacts) != 0 {
		t.Errorf("sync %+v", got.Result)
	}
	structured(t, call(t, cs, "overview", map[string]any{"part": "sync", "account": "me@example.net"}), &got)
	for _, cmd := range []string{"calendar.pending", "contacts.pending"} {
		if s := d.sentTo(cmd); s[len(s)-1].Params["account"] != "a2" {
			t.Errorf("%s %v", cmd, s[len(s)-1].Params)
		}
	}
}

// With nothing waiting and no conflict, sync says so in its answer; with something waiting, the
// result speaks for itself.
func TestSyncSaysWhenNothingWaits(t *testing.T) {
	empty := map[string]string{
		"calendar.pending": `{"count":0}`, "contacts.pending": `{"count":0}`, "mail.pending": `{"pending":[]}`,
		"calendar.conflicts": `{"conflicts":[]}`, "contacts.conflicts": `{"conflicts":null}`,
	}
	type answer struct {
		Answer string         `json:"answer"`
		Result map[string]any `json:"result"`
	}
	sync := func(t *testing.T, waits map[string]string, params map[string]any) answer {
		t.Helper()
		cs, d := openSession(t, map[string]protocol.Event{"accounts.list": ok(twoAccounts)})
		base := d.answer
		d.answer = func(req protocol.CommandRequest) protocol.Event {
			if p, has := waits[req.Command]; has {
				return ok(p)
			}
			if p, has := empty[req.Command]; has {
				return ok(p)
			}
			return base(req)
		}
		var got answer
		structured(t, call(t, cs, "overview", params), &got)
		return got
	}
	for name, params := range map[string]map[string]any{
		"every account": {"part": "sync"},
		"one account":   {"part": "sync", "account": "me@example.net"},
	} {
		if got := sync(t, nil, params); got.Answer == "" || len(got.Result) != 0 {
			t.Errorf("%s, nothing waits: %+v", name, got)
		}
	}
	for _, waits := range []map[string]string{
		{"calendar.pending": `{"count":2}`},
		{"mail.pending": `{"pending":[{"id":"p1","account":"a1","kind":"send","attempts":0}]}`},
		{"contacts.conflicts": `{"conflicts":[{"id":"x1","name":"Ann"}]}`},
	} {
		if got := sync(t, waits, map[string]any{"part": "sync"}); got.Answer != "" || len(got.Result) == 0 {
			t.Errorf("%v waits: %+v", waits, got)
		}
	}
}

// Under each account, a row keeps its own command's trust: a calendar's host and what an account's
// row says that is not ours come framed.
func TestOverviewFramesEachNestedRowByItsOwnTrust(t *testing.T) {
	cs, _ := openSession(t, map[string]protocol.Event{
		"accounts.list": ok(`{"accounts":[{"id":"a1","name":"Work","address":"me@example.org","error":"Mallory says"}]}`),
		"calendar.list": ok(`{"calendars":[{"id":"c1","account":"a1","name":"Family","host":"Mallory hosts"}]}`),
	})
	res := call(t, cs, "overview", nil)
	if out := unframed(t, res); strings.Contains(out, "Mallory") {
		t.Errorf("text outside a frame: %s", out)
	}
	if !strings.Contains(text(res), `"Family"`) {
		t.Errorf("the calendar's name is framed: %s", text(res))
	}
}

// A calendar of no account (a subscription) with a name a feed made huge is cut as an account's is.
func TestAHugeNameOfNoAccountIsCut(t *testing.T) {
	cs, _ := openSession(t, map[string]protocol.Event{
		"accounts.list": ok(twoAccounts),
		"calendar.list": ok(`{"calendars":[{"id":"c9","name":"` + strings.Repeat("Feed ", 3000) + `"}]}`),
	})
	res := call(t, cs, "overview", nil)
	if res.IsError || len(text(res)) > 2000 {
		t.Errorf("answer (%d characters) %.300s", len(text(res)), text(res))
	}
}

// The settings of many accounts with long signatures come in pages, each account's whole on one.
func TestManyAccountsSettingsComeInPages(t *testing.T) {
	var accts, fields []string
	for i := range 6 {
		id := fmt.Sprintf("a%d", i)
		accts = append(accts, fmt.Sprintf(`{"id":"%s","name":"N%d","address":"me%d@example.org"}`, id, i, i))
		fields = append(fields, fmt.Sprintf(`{"key":"signature.%s","account":"%s","title":"Signature","group":"Accounts","control":"text","value":"%s"}`,
			id, id, strings.Repeat("x", 6000)))
	}
	cs, d := openSession(t, map[string]protocol.Event{"accounts.list": ok(`{"accounts":[` + strings.Join(accts, ",") + `]}`)})
	d.snapshot = snapshotWith(fields...)
	seen, cursor := map[string]bool{}, ""
	for range 10 {
		args := map[string]any{"part": "settings"}
		if cursor != "" {
			args["cursor"] = cursor
		}
		var page struct {
			Result struct {
				Accounts []map[string]any `json:"accounts"`
			} `json:"result"`
			Next string `json:"next"`
		}
		structured(t, call(t, cs, "overview", args), &page)
		for _, a := range page.Result.Accounts {
			if s, _ := a["signature"].(string); len(s) == 6000 {
				seen[fmt.Sprint(a["account"])] = true
			}
		}
		if cursor = page.Next; cursor == "" {
			break
		}
	}
	if len(seen) != 6 {
		t.Errorf("accounts given whole: %v", seen)
	}
}

// A setting of one of an account's addresses is named by the account's address too.
func TestAnAddresssSettingNamesItsAccountByAddress(t *testing.T) {
	cs, d := openSession(t, map[string]protocol.Event{"accounts.list": ok(twoAccounts)})
	d.snapshot = snapshotWith(`{"key":"openpgp.a1/info@example.org","account":"a1","title":"OpenPGP","group":"Accounts","control":"toggle","value":true}`)
	out := text(call(t, cs, "overview", map[string]any{"part": "settings"}))
	if !strings.Contains(out, `"openpgp.me@example.org/info@example.org"`) || strings.Contains(out, "a1/") {
		t.Errorf("settings %s", out)
	}
}

// read_mail writes a long link short in the text; the HTML as sent keeps it whole.
func TestReadMailShortensLongLinks(t *testing.T) {
	long := "https://url8792.mail.example.org/ls/click?upn=" + strings.Repeat("a", 80)
	cs, _ := openSession(t, map[string]protocol.Event{"mail.read": ok(`{"messages":[{"id":"m1","text":"See [here](` + long +
		`) or ` + long + ` or https://example.org/short.","html":"<a href=\"` + long + `\">here</a>"}]}`)})
	var got struct {
		Result struct {
			Messages []struct{ Text, HTML string } `json:"messages"`
		} `json:"result"`
	}
	structured(t, call(t, cs, "read_mail", map[string]any{"id": "m1"}), &got)
	m := got.Result.Messages[0]
	if body := unframe(t, m.Text); strings.Contains(body, "upn=") || !strings.Contains(body, "[here](https://url8792.mail.example.org/…)") ||
		!strings.Contains(body, "https://example.org/short.") {
		t.Errorf("text %s", body)
	}
	if !strings.Contains(m.HTML, long) {
		t.Errorf("the HTML lost its link: %s", m.HTML)
	}
}

// A plain-text mail has no HTML to keep a long link whole: asked for the HTML as sent, read_mail
// gives the text's links in full instead.
func TestReadMailGivesAPlainTextMailsLinksInFullWithHTML(t *testing.T) {
	long := "https://example.org/api/support/reports/" + strings.Repeat("a", 80)
	cs, _ := openSession(t, map[string]protocol.Event{"mail.read": ok(`{"messages":[{"id":"m1","text":"Diagnostics: ` + long + `"}]}`)})
	var got struct {
		Result struct {
			Messages []struct{ Text string } `json:"messages"`
		} `json:"result"`
	}
	structured(t, call(t, cs, "read_mail", map[string]any{"id": "m1", "html": true}), &got)
	if body := unframe(t, got.Result.Messages[0].Text); !strings.Contains(body, long) {
		t.Errorf("the link is not whole: %s", body)
	}
}

// An empty field, a no, a reply-to that is the sender and a folder of no kind of its own are
// left out.
func TestEmptyAndRepeatedFieldsAreLeftOut(t *testing.T) {
	cs, _ := openSession(t, map[string]protocol.Event{"mail.read": ok(`{"messages":[{"id":"m1","cc":[],"flagged":false,"unread":true,` +
		`"from":{"name":"Bo","email":"bo@example.org"},"reply_to":[{"name":"Bo","email":"bo@example.org"}],"folder_kind":"other","attachments":[],"note":null,"size":0}]}`)})
	var got struct {
		Result struct {
			Messages []map[string]any `json:"messages"`
		} `json:"result"`
	}
	structured(t, call(t, cs, "read_mail", map[string]any{"id": "m1"}), &got)
	m := got.Result.Messages[0]
	for _, k := range []string{"cc", "flagged", "reply_to", "folder_kind", "attachments", "note"} {
		if v, there := m[k]; there {
			t.Errorf("%s is given: %v", k, v)
		}
	}
	if m["unread"] != true || m["size"] != float64(0) {
		t.Errorf("a yes or a number was left out: %v", m)
	}
}

// A tool's answer carries only the fields it names, at any depth, and the objects and lists they
// are in; everything else, text or not, is left out, whether the tool is terse or not.
func TestAnAnswerCarriesOnlyTheFieldsTheToolNames(t *testing.T) {
	cat := protocol.Catalog{Commands: []protocol.Command{{Name: "calendar.create_meeting", Class: protocol.ClassSend, Available: true,
		Trusted: []string{"id", "occurrence", "start", "response", "attendees_more"}}}}
	for _, terse := range []bool{true, false} {
		f := &fakeDaemon{catalog: &cat, answer: func(protocol.CommandRequest) protocol.Event {
			return ok(`{"event":{"id":"e1","start":"2026-12-01T09:00:00Z","title":"Plan","attendees_more":2,` +
				`"attendees":[{"email":"bo@example.org","response":"needsAction"}]},"rows":[{"id":"e2","occurrence":"o1","n":3}]}`)
		}}
		cs := connectWith(t, f, []Tool{{Name: "meeting", Class: protocol.ClassSend, Terse: terse, Only: []string{"id", "occurrence"},
			Uses: []string{"calendar.create_meeting"}, Call: func(ctx context.Context, c *Call) *sdk.CallToolResult {
				return c.Answer(ctx, "calendar.create_meeting", nil)
			}}})
		res := call(t, cs, "meeting", nil)
		b, _ := json.Marshal(res.StructuredContent)
		if want := `{"result":{"event":{"id":"e1"},"rows":[{"id":"e2","occurrence":"o1"}]}}`; res.IsError || string(b) != want {
			t.Errorf("terse %v: %s", terse, b)
		}
	}
}

// An account in full gives the owner's own values unframed, as the account list does: its name,
// address, user and server hosts; a DAV address found by a lookup stays framed (#154).
func TestAnAccountInFullGivesTheOwnersValuesUnframed(t *testing.T) {
	cs, _ := openSession(t, map[string]protocol.Event{
		"accounts.list": ok(twoAccounts),
		"accounts.get": ok(`{"account":{"id":"a1","name":"Work","address":"me@example.org","user":"me","auth":"password",` +
			`"imap":{"host":"imap.example.org","port":993,"security":"tls"},"smtp":{"host":"smtp.example.org","port":465,"security":"tls"},` +
			`"caldav":"https://dav.example.org/cal/"}}`),
	})
	out := text(call(t, cs, "overview", map[string]any{"part": "account", "account": "me@example.org"}))
	for _, v := range []string{`"Work"`, `"me@example.org"`, `"me"`, `"imap.example.org"`, `"smtp.example.org"`} {
		if !strings.Contains(out, v) {
			t.Errorf("%s is framed or missing: %s", v, out)
		}
	}
	if strings.Contains(out, `"https://dav.example.org/cal/"`) {
		t.Errorf("the DAV address came unframed: %s", out)
	}
}

// The sync part says what the engine is doing for each account that has work, as accounts.list
// gives it; an account at rest is left out.
func TestSyncListsEachAccountsWork(t *testing.T) {
	const working = `{"accounts":[{"id":"a1","name":"Work","address":"me@example.org","sync":{"state":"synced","pending":0,"work":[]}},` +
		`{"id":"a2","name":"Home","address":"me@example.net","sync":{"state":"syncing","pending":0,"work":[{"kind":"fetch_ahead","folder":"f7","done":340,"total":3258}]}}]}`
	cs, _ := openSession(t, map[string]protocol.Event{"accounts.list": ok(working)})
	var got struct {
		Result struct {
			Work []map[string]any `json:"work"`
		} `json:"result"`
	}
	structured(t, call(t, cs, "overview", map[string]any{"part": "sync"}), &got)
	if len(got.Result.Work) != 1 || got.Result.Work[0]["account"] != "me@example.net" {
		t.Fatalf("work %+v", got.Result.Work)
	}
	pieces, _ := got.Result.Work[0]["work"].([]any)
	if len(pieces) != 1 {
		t.Errorf("a2's work %+v", got.Result.Work[0])
	}
}

// The sync part of one account named by its address gives that account's work, as agents name
// accounts by address.
func TestSyncOfAnAccountNamedByAddressGivesItsWork(t *testing.T) {
	const working = `{"accounts":[{"id":"a1","name":"Work","address":"me@example.org","sync":{"state":"synced","pending":0,"work":[]}},` +
		`{"id":"a2","name":"Home","address":"me@example.net","sync":{"state":"syncing","pending":0,"work":[{"kind":"fetch_ahead","folder":"f7","done":340,"total":3258}]}}]}`
	cs, _ := openSession(t, map[string]protocol.Event{"accounts.list": ok(working)})
	var got struct {
		Result struct {
			Work []map[string]any `json:"work"`
		} `json:"result"`
	}
	structured(t, call(t, cs, "overview", map[string]any{"part": "sync", "account": "me@example.net"}), &got)
	if len(got.Result.Work) != 1 || got.Result.Work[0]["account"] != "me@example.net" {
		t.Fatalf("work %+v", got.Result.Work)
	}
}
