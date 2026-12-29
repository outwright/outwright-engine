// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/graphserver"
)

// TestGraphCalendarAndContacts is a session against a fake Graph on loopback: calendars and their
// events, read and written, answered and forwarded; and contact folders and contacts with their
// photos.
func TestGraphCalendarAndContacts(t *testing.T) {
	ctx := context.Background()
	server, client, _ := withGraph(t)
	home := server.AddCalendar(graphserver.Calendar{Name: "Calendar", Color: "#2f6fdb", Default: true})

	if !t.Run("calendars are listed with colour and rights, and the view sends its window", func(t *testing.T) {
		shared := server.AddCalendar(graphserver.Calendar{Name: "Holidays", ReadOnly: true})
		calendars, err := client.Calendars(ctx)
		want := []Calendar{{ID: home, Name: "Calendar", Color: 0x2F6FDB, HasColor: true, CanEdit: true, IsDefault: true}, {ID: shared, Name: "Holidays"}}
		if err != nil || !reflect.DeepEqual(calendars, want) || calendars[0].Path() != "me/calendars/"+home {
			t.Fatalf("got %+v, %v", calendars, err)
		}
		single := server.PutEvent(jsonOf(t, singleEvent()), home)
		series := server.PutEvent(jsonOf(t, weeklySeries()), home)
		stubs, err := client.CalendarView(ctx, cal(home), utc(t, "2026-03-01T00:00:00Z"), utc(t, "2026-03-15T00:00:00Z"))
		if err != nil {
			t.Fatal(err)
		}
		var singles []string
		occurrences := 0
		for _, s := range stubs {
			if s.Type == "singleInstance" {
				singles = append(singles, s.ID)
			}
			if s.SeriesID == series {
				occurrences++
			}
		}
		if !reflect.DeepEqual(singles, []string{single}) || occurrences != 2 {
			t.Errorf("singles %v, %d occurrences", singles, occurrences)
		}
		asked := queryOf(t, server, "calendarView")
		selected := strings.Split(asked.Get("$select"), ",")
		slices.Sort(selected)
		if asked.Get("startDateTime") != "2026-03-01T00:00:00Z" || asked.Get("endDateTime") != "2026-03-15T00:00:00Z" ||
			!reflect.DeepEqual(selected, []string{"changeKey", "id", "seriesMasterId", "type"}) {
			t.Errorf("window %v", asked)
		}
	}) {
		return
	}

	series := server.PutEvent(jsonOf(t, weeklySeries()), home)
	single := server.PutEvent(jsonOf(t, singleEvent()), home)
	if !t.Run("events are read as Graph sends them", func(t *testing.T) {
		if key, ok, err := client.ChangeKey(ctx, series); key != "ck1" || !ok || err != nil {
			t.Errorf("%q %v %v", key, ok, err)
		}
		if asked := queryOf(t, server, "events/"+series); asked.Get("$select") != "id,changeKey" {
			t.Errorf("select %q", asked.Get("$select"))
		}
		server.CancelOccurrence(series, "2026-03-09")
		server.AddException(series, utc(t, "2026-03-16T08:00:00Z"), jsonOf(t, map[string]any{"subject": "Moved"}))
		held, ok, err := client.Series(ctx, series)
		if err != nil || !ok || held.ID != series || held.ETag != `W/"ck1"` {
			t.Fatalf("%+v %v %v", held, ok, err)
		}
		o := object(t, held.Data)
		exceptions, _ := o["exceptionOccurrences"].([]any)
		if !reflect.DeepEqual(o["cancelledOccurrences"], []any{"OID." + series + ".2026-03-09"}) || len(exceptions) != 1 || exceptions[0].(map[string]any)["subject"] != "Moved" {
			t.Errorf("cancelled %v, exceptions %v", o["cancelledOccurrences"], exceptions)
		}
		asked := queryOf(t, server, "events/"+series)
		if !slices.Contains(strings.Split(asked.Get("$select"), ","), "cancelledOccurrences") || !strings.HasPrefix(asked.Get("$expand"), "exceptionOccurrences") {
			t.Errorf("asked %v", asked)
		}
		if _, _, err := client.Event(ctx, single); err != nil {
			t.Fatal(err)
		}
		if got := server.Requests()[len(server.Requests())-1].Header.Get("Prefer"); got != `outlook.body-content-type="text"` {
			t.Errorf("prefer %q", got)
		}
		_, ok1, err1 := client.Event(ctx, "nope")
		_, ok2, err2 := client.Series(ctx, "nope")
		if ok1 || ok2 || err1 != nil || err2 != nil {
			t.Errorf("a missing event: %v %v %v %v", ok1, ok2, err1, err2)
		}
		if _, ok, err := client.ChangeKey(ctx, "nope"); ok || err != nil {
			t.Errorf("a missing change key: %v %v", ok, err)
		}
		found, err := client.Instances(ctx, series, utc(t, "2026-03-23T00:00:00Z"), utc(t, "2026-03-24T00:00:00Z"))
		if err != nil || len(found) != 1 || !found[0].OriginalStart.Equal(utc(t, "2026-03-23T08:00:00Z")) || found[0].ID != "occ."+series+".2026-03-23" {
			t.Errorf("instances %+v, %v", found, err)
		}
		if !WantsResponse([]byte(`{}`)) || WantsResponse([]byte(`{"responseRequested":false}`)) || !WantsResponse([]byte(`nope`)) {
			t.Error("responseRequested")
		}
		if at, ok := Instant("2026-03-02T08:00:00.1234567Z"); !ok || !at.Equal(time.Date(2026, 3, 2, 8, 0, 0, 123456700, time.UTC)) {
			t.Errorf("%v %v", at, ok)
		}
		for _, bad := range []any{"2026-03-02T08:00:00", 7, strings.Repeat("9", 41)} {
			if _, ok := Instant(bad); ok {
				t.Errorf("%v read", bad)
			}
		}
		if _, ok := ParseEvent([]byte(`{"id":"e"}`)); ok {
			t.Error("an event without an ETag was read")
		}
	}) {
		return
	}

	if !t.Run("an event is created with its marker, found by it, updated, answered, forwarded and deleted", func(t *testing.T) {
		made, err := client.CreateEvent(ctx, map[string]any{"subject": "New"}, eventCreateID, cal(home))
		if err != nil || made.ID == "" || made.ETag == "" {
			t.Fatalf("made %+v, %v", made, err)
		}
		var sent graphserver.Request
		for _, r := range server.Requests() {
			if r.Method == "POST" && strings.HasSuffix(r.Path, "/events") {
				sent = r
			}
		}
		body := object(t, sent.Body)
		props, _ := body["singleValueExtendedProperties"].([]any)
		if body["transactionId"] != eventCreateID || len(props) != 1 || props[0].(map[string]any)["id"] != CreateMarkerID || props[0].(map[string]any)["value"] != eventCreateID ||
			!strings.HasPrefix(sent.Path, "/v1.0/me/calendars/"+home+"/events") {
			t.Errorf("create %s %v", sent.Path, body)
		}
		if found, ok, err := client.FindEvent(ctx, eventCreateID, cal(home)); !ok || err != nil || found.ID != made.ID {
			t.Errorf("find %+v %v %v", found, ok, err)
		}
		if _, ok, err := client.FindEvent(ctx, "11111111-2222-3333-4444-555555555555", cal(home)); ok || err != nil {
			t.Errorf("find none: %v %v", ok, err)
		}
		if _, _, err := client.FindEvent(ctx, "x' or 1 eq 1", cal(home)); !errors.Is(err, ErrMalformed) {
			t.Errorf("an unsafe id: %v", err)
		}
		if _, err := client.CreateEvent(ctx, map[string]any{}, "x'", cal(home)); !errors.Is(err, ErrMalformed) {
			t.Errorf("an unsafe create id: %v", err)
		}
		current, ok, err := client.Event(ctx, single)
		if err != nil || !ok {
			t.Fatalf("event %v %v", ok, err)
		}
		updated, err := client.UpdateEvent(ctx, single, map[string]any{"subject": "Dinner"}, current.ETag)
		if err != nil || updated.ETag == current.ETag {
			t.Fatalf("%+v %v", updated, err)
		}
		if _, err := client.UpdateEvent(ctx, single, map[string]any{"subject": "Late"}, current.ETag); !errors.Is(err, ErrPreconditionFailed) {
			t.Errorf("a stale update: %v", err)
		}
		// An answer goes to the event's action, with a comment only when there is one, and a proposal
		// of a new time in UTC with a tentative answer only.
		if err := client.Respond(ctx, single, AnswerTentativelyAccept, true, "Maybe", nil); err != nil {
			t.Fatal(err)
		}
		if b := object(t, lastRequest(t, server, "/tentativelyAccept").Body); b["sendResponse"] != true || b["comment"] != "Maybe" {
			t.Errorf("body %v", b)
		}
		slot := &TimeSlot{Start: utc(t, "2026-03-05T09:00:00Z"), End: utc(t, "2026-03-05T10:00:00Z")}
		if err := client.Respond(ctx, single, AnswerTentativelyAccept, true, "", slot); err != nil {
			t.Fatal(err)
		}
		proposed, _ := object(t, lastRequest(t, server, "/tentativelyAccept").Body)["proposedNewTime"].(map[string]any)
		start, _ := proposed["start"].(map[string]any)
		end, _ := proposed["end"].(map[string]any)
		if start["dateTime"] != "2026-03-05T09:00:00" || start["timeZone"] != "UTC" || end["dateTime"] != "2026-03-05T10:00:00" {
			t.Errorf("proposed %v", proposed)
		}
		if err := client.Respond(ctx, single, AnswerAccept, false, "", nil); err != nil {
			t.Fatal(err)
		}
		accept := object(t, lastRequest(t, server, "/accept").Body)
		if _, hasComment := accept["comment"]; hasComment {
			t.Error("an empty comment was sent")
		}
		if _, hasSlot := accept["proposedNewTime"]; hasSlot {
			t.Error("a proposal went with an accept")
		}
		if err := client.ForwardEvent(ctx, single, []string{"cy@example.org", "dee@example.org"}, "FYI"); err != nil {
			t.Fatal(err)
		}
		forwarded := lastRequest(t, server, "/forward")
		fb := object(t, forwarded.Body)
		to, _ := fb["toRecipients"].([]any)
		first, _ := to[0].(map[string]any)
		if address, _ := first["emailAddress"].(map[string]any); len(to) != 2 || fb["comment"] != "FYI" || address["address"] != "cy@example.org" || !strings.HasSuffix(forwarded.Path, "/events/"+single+"/forward") {
			t.Errorf("forward %s %v", forwarded.Path, fb)
		}
		before := len(server.AllEventsJSON())
		latest, _, _ := client.Event(ctx, single)
		for range 2 {
			if err := client.DeleteEvent(ctx, single, latest.ETag); err != nil {
				t.Fatal(err)
			}
		}
		if len(server.AllEventsJSON()) != before-1 {
			t.Error("the event is still there")
		}
	}) {
		return
	}

	t.Run("contact folders and contacts, with their ETag and photo", func(t *testing.T) {
		family := server.AddFolder("Family")
		folders, err := client.Folders(ctx)
		if want := []Folder{{Path: "me", Name: "Contacts"}, {Path: "me/contactFolders/" + family, Name: "Family"}}; err != nil || !reflect.DeepEqual(folders, want) {
			t.Fatalf("folders %v, %v", folders, err)
		}
		id := server.Put(jsonOf(t, fullContact()), "")
		server.Put(jsonOf(t, map[string]any{"displayName": "Mor"}), family)
		inFamily, err := client.Contacts(ctx, Folder{Path: "me/contactFolders/" + family, Name: "Family"})
		if err != nil || len(inFamily) != 1 || inFamily[0].Fields.DisplayName != "Mor" {
			t.Errorf("a folder's own: %v, %v", inFamily, err)
		}
		all, err := client.Contacts(ctx, DefaultFolder)
		if err != nil || len(all) != 1 || all[0].ID != id || all[0].ETag != `W/"1"` {
			t.Fatalf("%v %v", all, err)
		}
		f := all[0].Fields
		if f.GivenName != "Maja" || f.Surname != "Ek" || f.DisplayName != "Maja Ek" || f.CompanyName != "Ek AB" || f.PersonalNotes != "Met in Lund" || f.JobTitle != "Chief" || f.MobilePhone != "+46 70 111" ||
			!reflect.DeepEqual(f.Emails, []string{"maja@example.org", "ek@example.org"}) || f.EmailNames["maja@example.org"] != "Maja" || len(f.EmailNames) != 1 ||
			!reflect.DeepEqual(f.BusinessPhones, []string{"+46 8 222"}) || !reflect.DeepEqual(f.HomePhones, []string{"+46 8 333", "+46 8 444"}) ||
			!reflect.DeepEqual(f.Home, &Address{Street: "Storgatan 1", City: "Lund", PostalCode: "222 22", CountryOrRegion: "Sweden"}) || f.Business != nil || f.Other != nil {
			t.Errorf("fields %+v", f)
		}
		// Wrong types read as empty, a contact without an id or ETag is skipped, and a long note is cut
		// and found in full for writing back.
		c, ok := parseContact(jsonOf(t, map[string]any{"id": "c1", "@odata.etag": "e", "givenName": 7, "surname": nil, "emailAddresses": "nope",
			"businessPhones": []any{1, "+46 1"}, "homeAddress": map[string]any{"street": []any{"x"}}, "mobilePhone": []any{"a"}}))
		if !ok || c.Fields.GivenName != "" || len(c.Fields.Emails) != 0 || c.Fields.Home != nil || !reflect.DeepEqual(c.Fields.BusinessPhones, []string{"+46 1"}) {
			t.Errorf("wrong types: %+v", c)
		}
		page := jsonOf(t, map[string]any{"value": []any{map[string]any{"displayName": "No id"}, map[string]any{"id": "c1", "@odata.etag": "e1"}}})
		if cs, _, err := contactPage(page); err != nil || len(cs) != 1 || cs[0].ID != "c1" {
			t.Errorf("skipped: %v %v", cs, err)
		}
		note := strings.Repeat("é", maxString+5)
		data := jsonOf(t, map[string]any{"id": "c1", "@odata.etag": "e1", "personalNotes": note})
		cut, ok := FieldsOf(data)
		if !ok || len([]rune(cut.PersonalNotes)) != maxString {
			t.Fatalf("a note of %d", len([]rune(cut.PersonalNotes)))
		}
		if full, ok := FullNote(data, cut.PersonalNotes); !ok || full != note {
			t.Error("the full note was not found")
		}
		if _, ok := FullNote(data, "other"); ok {
			t.Error("an edited note was taken for the cut one")
		}

		// A create carries the marker, and a lost answer is found by it; an unsafe id is refused.
		server.DropAnswerOfNextPost()
		if _, err := client.Create(ctx, ContactFields{DisplayName: "Lost"}, contactCreateID, DefaultFolder); !errors.Is(err, ErrNet) {
			t.Fatalf("a lost answer: %v", err)
		}
		marker, _ := object(t, lastRequest(t, server, "contacts").Body)["singleValueExtendedProperties"].([]any)
		if len(marker) != 1 || marker[0].(map[string]any)["id"] != CreateMarkerID || marker[0].(map[string]any)["value"] != contactCreateID {
			t.Errorf("marker %v", marker)
		}
		if found, ok, err := client.Find(ctx, contactCreateID, DefaultFolder); err != nil || !ok || found.Fields.DisplayName != "Lost" {
			t.Fatalf("found %v %v %v", found, ok, err)
		}
		if _, ok, err := client.Find(ctx, "00000000-0000-0000-0000-000000000000", DefaultFolder); ok || err != nil {
			t.Errorf("found none: %v %v", ok, err)
		}
		if _, _, err := client.Find(ctx, "x' or 1 eq 1 or '", DefaultFolder); !errors.Is(err, ErrMalformed) {
			t.Errorf("an unsafe id: %v", err)
		}

		// An update sends only our properties, with the job title, and a stale one is refused.
		updated, err := client.Update(ctx, id, ContactFields{GivenName: "Maja", Surname: "Berg", JobTitle: "Kock"}, `W/"1"`)
		if err != nil || updated.Fields.Surname != "Berg" || updated.Fields.JobTitle != "Kock" || updated.ETag != `W/"2"` {
			t.Fatalf("%v %v", updated, err)
		}
		patch := lastRequest(t, server, id)
		if patch.Header.Get("If-Match") != `W/"1"` {
			t.Errorf("if-match %q", patch.Header.Get("If-Match"))
		}
		for key := range object(t, patch.Body) {
			if !OwnProperties[key] {
				t.Errorf("%s written", key)
			}
		}
		if object(t, server.ContactsJSON("")[0])["nickName"] != "Majsan" {
			t.Error("a property not ours was lost")
		}
		server.Edit(id, "surname", "Elsewhere")
		if _, err := client.Update(ctx, id, ContactFields{Surname: "Mine"}, `W/"2"`); !errors.Is(err, ErrPreconditionFailed) {
			t.Errorf("a stale update: %v", err)
		}

		// A photo is put as a JPEG and read back; one past the cap is not read, nor written.
		if none, err := client.Photo(ctx, id); none != nil || err != nil {
			t.Fatalf("none yet: %v %v", none, err)
		}
		jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 1, 2, 3}
		if err := client.SetPhoto(ctx, id, jpeg); err != nil {
			t.Fatal(err)
		}
		put := server.Requests()[len(server.Requests())-1]
		if put.Method != "PUT" || !strings.HasSuffix(put.Path, "/me/contacts/"+id+"/photo/$value") || put.Header.Get("Content-Type") != "image/jpeg" || !bytes.Equal(put.Body, jpeg) {
			t.Errorf("put %+v", put)
		}
		if read, err := client.Photo(ctx, id); err != nil || !bytes.Equal(read, jpeg) {
			t.Errorf("read back %v %v", read, err)
		}
		server.SetPhoto(id, make([]byte, MaxPhotoBytes+1))
		if capped, err := client.Photo(ctx, id); capped != nil || err != nil {
			t.Errorf("past the cap: %d bytes, %v", len(capped), err)
		}
		if err := client.SetPhoto(ctx, id, make([]byte, MaxPhotoBytes+1)); !errors.Is(err, ErrTooLarge) {
			t.Errorf("a photo past the cap written: %v", err)
		}

		// A contact by id, deleted twice, and gone.
		got, ok, err := client.Contact(ctx, id)
		if !ok || err != nil || got.ID != id {
			t.Fatalf("by id %v %v %v", got, ok, err)
		}
		for range 2 {
			if err := client.Delete(ctx, id, got.ETag); err != nil {
				t.Fatal(err)
			}
		}
		if _, ok, err := client.Contact(ctx, id); ok || err != nil {
			t.Errorf("gone: %v %v", ok, err)
		}
	})
}
