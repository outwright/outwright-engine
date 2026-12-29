// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"bytes"
	"errors"
	"github.com/outwright/outwright-engine/adapters/retry"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/failure"
)

// TestGraphContacts is one OAuth account whose contacts are on a fake Graph: they come in by sync,
// the owner's changes and photos go out through the queue, and Graph's trouble is met. Every step
// has contacts of its own, named by the step, so what one leaves does not reach the next.
func TestGraphContacts(t *testing.T) {
	h := withGraphContacts(t)
	s := h.syncer()
	// named is the stored contact of the name.
	named := func(name string) model.Contact {
		t.Helper()
		for _, c := range h.all() {
			if c.Details.Name() == name {
				return c
			}
		}
		t.Fatalf("no contact %q among %v", name, h.names())
		return model.Contact{}
	}
	// onGraph puts a contact on Graph, syncs, and gives its id there and the contact held.
	onGraph := func(given, surname string, more map[string]any) (string, model.Contact) {
		t.Helper()
		fields := map[string]any{"givenName": given, "surname": surname}
		for k, v := range more {
			fields[k] = v
		}
		id := h.graph.Put(graphJSON(fields), "")
		h.must(s.Sync(h.ctx))
		return id, named(given + " " + surname)
	}
	// serverField is a field of the contact on Graph.
	serverField := func(id, key string) any {
		t.Helper()
		for _, c := range h.serverContacts() {
			if c["id"] == id {
				return c[key]
			}
		}
		t.Fatalf("no contact %s on Graph", id)
		return nil
	}
	pass := func(d time.Duration) { h.clock.offset.Add(int64(d)) }
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 7}

	if !t.Run("Graph's folders become address books and its contacts arrive with their details, by ETag, and are removed when gone unless the owner changed them", func(t *testing.T) {
		family := h.graph.AddFolder("Family")
		h.graph.Put(graphJSON(map[string]any{
			"givenName": "Maja", "surname": "Ek", "companyName": "Ek AB", "personalNotes": "Lund",
			"emailAddresses": []any{map[string]any{"address": "maja@example.org"}}, "mobilePhone": "+46 70 1",
			"businessPhones": []any{"+46 8 2"}, "homePhones": []any{"+46 8 3"},
			"homeAddress":     map[string]any{"street": "Storgatan 1", "city": "Lund"},
			"businessAddress": map[string]any{"city": "Malmö"}, "otherAddress": map[string]any{"countryOrRegion": "Sweden"},
		}), "")
		changing := h.graph.Put(graphJSON(map[string]any{"givenName": "Cia", "surname": "Ceder"}), "")
		gone := h.graph.Put(graphJSON(map[string]any{"displayName": "Gone Soon"}), "")
		kept := h.graph.Put(graphJSON(map[string]any{"givenName": "Kept", "surname": "Own"}), "")
		h.must(s.Sync(h.ctx))
		books, err := h.store.AddressBooks(h.ctx, h.account.ID)
		h.must(err)
		var bookNames, hrefs []string
		for _, b := range books {
			bookNames, hrefs = append(bookNames, b.Name), append(hrefs, b.Href)
			if b.IsReadOnly {
				t.Error("a read-only folder")
			}
		}
		if !slices.Equal(bookNames, []string{"Contacts", "Family"}) || !slices.Equal(hrefs, []string{"me", "me/contactFolders/" + family}) {
			t.Errorf("books %v %v", bookNames, hrefs)
		}
		want := model.ContactDetails{GivenName: "Maja", FamilyName: "Ek", Organization: "Ek AB", Note: "Lund",
			Emails:    []model.Labeled{{Label: "other", Value: "maja@example.org"}},
			Phones:    []model.Labeled{{Label: "mobile", Value: "+46 70 1"}, {Label: "work", Value: "+46 8 2"}, {Label: "home", Value: "+46 8 3"}},
			Addresses: []model.PostalAddress{{Label: "home", Street: "Storgatan 1", Locality: "Lund"}, {Label: "work", Locality: "Malmö"}, {Label: "other", Country: "Sweden"}}}
		if d := named("Maja Ek").Details; !d.Equal(want) {
			t.Errorf("details %+v", d)
		}
		if found, err := h.store.ContactsWithEmail(h.ctx, "maja@example.org"); err != nil || len(found) != 1 {
			t.Errorf("%d by address, %v", len(found), err)
		}
		h.graph.Edit(changing, "surname", "Cedar")
		h.must(h.store.UpdateContact(h.ctx, named("Kept Own").ID, model.ContactDetails{GivenName: "Kept", FamilyName: "Mine"}))
		h.graph.Remove(gone)
		h.graph.Remove(kept)
		h.graph.FailNext(503)
		_ = s.Sync(h.ctx)
		h.must(s.Sync(h.ctx))
		if got := h.names(); slices.Contains(got, "Gone Soon") || !slices.Contains(got, "Cia Cedar") || !slices.Contains(got, "Kept Mine") {
			t.Errorf("names %v", got)
		}
		h.must(h.store.DeleteContact(h.ctx, named("Kept Mine").ID))
		h.must(s.RunChanges(h.ctx))
	}) {
		return
	}

	if !t.Run("a new contact is posted, a lost answer makes no duplicate, an edit is patched with If-Match and keeps what the app does not show, a stale edit keeps both versions, a delete is sent", func(t *testing.T) {
		before := len(h.serverContacts())
		_, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Ny", FamilyName: "Person",
			Emails: []model.Labeled{{Label: "other", Value: "ny@example.org"}}}, nil, h.defaultBook())
		h.must(err)
		h.must(s.RunChanges(h.ctx))
		tags, err := h.store.RemoteContactETags(h.ctx, h.defaultBook())
		h.must(err)
		if len(h.serverContacts()) != before+1 || h.pendingCount() != 0 || len(tags) == 0 {
			t.Fatalf("%d made, %d pending", len(h.serverContacts())-before, h.pendingCount())
		}
		_, err = h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Once", FamilyName: "Only"}, nil, h.defaultBook())
		h.must(err)
		h.graph.DropAnswerOfNextPost()
		_ = s.RunChanges(h.ctx)
		h.must(s.Sync(h.ctx))
		h.must(s.Sync(h.ctx))
		if len(h.serverContacts()) != before+2 || h.pendingCount() != 0 || len(h.names()) < 2 {
			t.Fatalf("%d on Graph, %d pending", len(h.serverContacts())-before, h.pendingCount())
		}
		// An edit: patched with If-Match; nickname and the address names survive; job title and a long note both ways.
		long := strings.Repeat("Lund ", 20_000)
		id, bo := onGraph("Ed", "Berg", map[string]any{"nickName": "Bosse", "jobTitle": "Chief", "personalNotes": long,
			"emailAddresses": []any{map[string]any{"name": "Ed at work", "address": "ed@example.org"}}})
		if bo.Details.Title != "Chief" {
			t.Fatalf("title %q", bo.Details.Title)
		}
		d := bo.Details
		d.FamilyName, d.Title = "Björk", "Cook"
		h.must(h.store.UpdateContact(h.ctx, bo.ID, d))
		h.must(s.RunChanges(h.ctx))
		patches := h.requests(http.MethodPatch)
		emails, _ := serverField(id, "emailAddresses").([]any)
		first, _ := emails[0].(map[string]any)
		if len(patches) == 0 || patches[len(patches)-1].Header.Get("If-Match") == "" || serverField(id, "surname") != "Björk" || serverField(id, "jobTitle") != "Cook" ||
			serverField(id, "nickName") != "Bosse" || serverField(id, "personalNotes") != long || len(emails) != 1 || first["name"] != "Ed at work" || h.pendingCount() != 0 {
			t.Fatalf("not sent as it should be: %v", serverField(id, "surname"))
		}
		// A stale edit keeps both versions; the contact gone from Graph fails.
		h.must(h.store.UpdateContact(h.ctx, bo.ID, model.ContactDetails{GivenName: "Ed", FamilyName: "Mine"}))
		h.graph.Edit(id, "surname", "Theirs")
		h.must(s.RunChanges(h.ctx))
		stale := named("Ed Theirs")
		if stale.Conflict == nil || stale.Conflict.FamilyName != "Mine" {
			t.Fatalf("contact %+v", stale)
		}
		h.must(h.store.DiscardContactConflict(h.ctx, stale.ID))
		h.must(h.store.UpdateContact(h.ctx, bo.ID, model.ContactDetails{GivenName: "Ed", FamilyName: "Late"}))
		h.graph.Remove(id)
		h.must(s.RunChanges(h.ctx))
		if !named("Ed Late").ChangeFailed {
			t.Error("an edit of a contact gone from Graph did not fail")
		}
		h.must(h.store.DeleteContact(h.ctx, bo.ID))
		h.must(s.RunChanges(h.ctx))
		// A delete is sent, with and without an ETag, and one gone from Graph is done.
		idA, a := onGraph("Del", "A", nil)
		_, b := onGraph("Del", "B", nil)
		idC, c := onGraph("Del", "C", nil)
		pending, err := h.store.PendingContactChanges(h.ctx, h.account.ID)
		h.must(err)
		_ = pending
		h.must(h.store.UpdateContact(h.ctx, b.ID, model.ContactDetails{GivenName: "Del", FamilyName: "B2"}))
		p, err := h.store.PendingContactChanges(h.ctx, h.account.ID)
		h.must(err)
		h.must(h.store.ContactChangeDone(h.ctx, b.ID, storeDone(p[0].Href, p[0].Revision)))
		for _, id := range []model.ContactID{a.ID, b.ID, c.ID} {
			h.must(h.store.DeleteContact(h.ctx, id))
		}
		h.graph.Remove(idC)
		deletes := len(h.requests(http.MethodDelete))
		h.must(s.RunChanges(h.ctx))
		if _, ok := serverFieldOrNil(h, idA); ok || h.pendingCount() != 0 || len(h.requests(http.MethodDelete)) <= deletes {
			t.Errorf("still there, or %d pending", h.pendingCount())
		}
		noTag := false
		for _, r := range h.requests(http.MethodDelete)[deletes:] {
			if r.Header.Get("If-Match") == "" {
				noTag = true
			}
		}
		if !noTag {
			t.Error("the delete of a contact held without an ETag carried one")
		}
	}) {
		return
	}

	if !t.Run("a refusal fails the change for good, throttling stops the queue without counting, trouble fails a change after ten tries, hourly 500s too, and throttling then a refused token is survived", func(t *testing.T) {
		_, refused := onGraph("Tr", "Refused", nil)
		h.must(h.store.UpdateContact(h.ctx, refused.ID, model.ContactDetails{GivenName: "Tr", FamilyName: "Bad"}))
		h.graph.FailNext(400)
		h.must(s.RunChanges(h.ctx))
		if !named("Tr Bad").ChangeFailed || h.pendingCount() != 0 {
			t.Fatal("a refusal did not fail the change")
		}
		_, throttled := onGraph("Tr", "Throttled", nil)
		h.must(h.store.UpdateContact(h.ctx, throttled.ID, model.ContactDetails{GivenName: "Tr", FamilyName: "Later"}))
		for range lasting(429) {
			h.graph.FailNext(429)
		}
		var se *SyncError
		if err := s.RunChanges(h.ctx); !errors.As(err, &se) || se.Code() != "graph.throttled" {
			t.Fatalf("err = %v", err)
		}
		attempts, err := h.store.ContactChangeAttempted(h.ctx, throttled.ID, -1, "", time.Now(), 10*time.Minute)
		h.must(err)
		if h.pendingCount() != 1 || attempts != 0 {
			t.Fatalf("%d pending, %d attempts", h.pendingCount(), attempts)
		}
		// Busy servers never fail it, however long they last; once it takes it the change goes.
		for _, status := range []int{503, 429, 408} {
			for range 3 * serverAttempts {
				for range lastingPost(status) {
					h.graph.FailNext(status)
				}
				_ = s.RunChanges(h.ctx)
				pass(11 * time.Minute)
			}
			if named("Tr Later").ChangeFailed || h.pendingCount() != 1 {
				t.Fatalf("%d failed the change", status)
			}
		}
		h.must(s.RunChanges(h.ctx))
		if h.pendingCount() != 0 {
			t.Fatal("not sent")
		}
		// Other trouble counts once in ten minutes: ten tries fail it.
		_, locked := onGraph("Tr", "Locked", nil)
		h.must(h.store.UpdateContact(h.ctx, locked.ID, model.ContactDetails{GivenName: "Tr", FamilyName: "Stuck"}))
		for range 3 * serverAttempts {
			h.graph.FailNext(423)
			_ = s.RunChanges(h.ctx)
			pass(time.Second)
		}
		for try := 2; try < serverAttempts; try++ {
			pass(10 * time.Minute)
			h.graph.FailNext(423)
			_ = s.RunChanges(h.ctx)
			if named("Tr Stuck").ChangeFailed {
				t.Fatalf("failed at try %d", try)
			}
		}
		pass(10 * time.Minute)
		h.graph.FailNext(423)
		_ = s.RunChanges(h.ctx)
		if !named("Tr Stuck").ChangeFailed || h.pendingCount() != 0 {
			t.Fatalf("not failed after its tries: %d pending", h.pendingCount())
		}
		// A lasting 500 fails the change after hourly tries.
		_, lasting500 := onGraph("Tr", "Lasting", nil)
		h.must(h.store.UpdateContact(h.ctx, lasting500.ID, model.ContactDetails{GivenName: "Tr", FamilyName: "Down"}))
		for range 6 * (serverAttempts - 1) {
			h.graph.FailNext(500)
			_ = s.RunChanges(h.ctx)
			pass(10 * time.Minute)
			if named("Tr Down").ChangeFailed || h.pendingCount() != 1 {
				t.Fatalf("failed early: %d pending", h.pendingCount())
			}
		}
		h.graph.FailNext(500)
		_ = s.RunChanges(h.ctx)
		if !named("Tr Down").ChangeFailed || h.pendingCount() != 0 {
			t.Fatalf("a lasting 500 did not fail the change: %d pending", h.pendingCount())
		}
		// Throttling, then a token refused a moment after it was renewed: renewed once, never a sign-in.
		id, token := onGraph("Tr", "Token", nil)
		h.must(h.store.UpdateContact(h.ctx, token.ID, model.ContactDetails{GivenName: "Tr", FamilyName: "Through"}))
		for range lasting(429) {
			h.graph.FailNext(429)
		}
		h.graph.FailNext(401)
		if err := s.Sync(h.ctx); !errors.As(err, &se) || se.Code() != "graph.throttled" {
			t.Fatalf("err = %v", err)
		}
		renewals := h.oauth.Requests()
		h.must(s.Sync(h.ctx))
		if h.oauth.Requests() == renewals || serverField(id, "surname") != "Through" {
			t.Errorf("%d renewals", h.oauth.Requests()-renewals)
		}
	}) {
		return
	}

	if !t.Run("a photo from the app goes to Graph, an edit after it is no conflict, a failed upload is tried again alone, a server edit during it is not lost, and one Graph keeps refusing is given up, kept and can be tried again", func(t *testing.T) {
		id, bo := onGraph("Ph", "Photo", nil)
		h.must(h.store.UpdateContactAndPhoto(h.ctx, bo.ID, bo.Details, ownPhoto))
		h.must(s.RunChanges(h.ctx))
		if got, _ := h.graph.Photo(id); !bytes.Equal(got, ownPhoto) {
			t.Fatal("the photo did not go")
		}
		d := named("Ph Photo").Details
		d.FamilyName = "Björk"
		h.must(h.store.UpdateContact(h.ctx, bo.ID, d))
		h.must(s.RunChanges(h.ctx))
		h.must(s.Sync(h.ctx))
		after := named("Ph Björk")
		if got, _ := h.graph.Photo(id); after.Conflict != nil || after.ChangeFailed || serverField(id, "surname") != "Björk" || !bytes.Equal(got, ownPhoto) || !bytes.Equal(after.Photo, ownPhoto) {
			t.Fatalf("after %+v", after)
		}
		// A new contact's photo goes with it.
		_, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Ph", FamilyName: "New"}, ownPhoto, h.defaultBook())
		h.must(err)
		h.must(s.RunChanges(h.ctx))
		var newID string
		for _, c := range h.serverContacts() {
			if c["surname"] == "New" {
				newID, _ = c["id"].(string)
			}
		}
		if got, _ := h.graph.Photo(newID); newID == "" || !bytes.Equal(got, ownPhoto) {
			t.Error("a new contact's photo did not go")
		}
		// A failed upload is tried again alone; a server edit during it is not lost.
		id2, retry := onGraph("Ph", "Retry", nil)
		h.graph.FailNextPhoto(500)
		h.must(h.store.UpdateContactAndPhoto(h.ctx, retry.ID, retry.Details, ownPhoto))
		_ = s.RunChanges(h.ctx)
		if _, ok := h.graph.Photo(id2); ok {
			t.Fatal("the failed photo is there")
		}
		requests := len(h.graph.Requests())
		h.must(s.RunChanges(h.ctx))
		for _, r := range h.graph.Requests()[requests:] {
			if r.Method == http.MethodPatch {
				t.Error("the fields went again")
			}
		}
		waiting, err := h.store.PhotosToSend(h.ctx, h.account.ID)
		h.must(err)
		if got, _ := h.graph.Photo(id2); !bytes.Equal(got, ownPhoto) || len(waiting) != 0 || named("Ph Retry").Conflict != nil {
			t.Errorf("%d waiting", len(waiting))
		}
		id3, during := onGraph("Ph", "During", nil)
		h.graph.EditAfterNextPhoto("surname", "Elsewhere")
		h.must(h.store.UpdateContactAndPhoto(h.ctx, during.ID, during.Details, ownPhoto))
		h.must(s.RunChanges(h.ctx))
		h.must(s.Sync(h.ctx))
		if named("Ph Elsewhere").ID != during.ID || serverField(id3, "surname") != "Elsewhere" {
			t.Error("the other client's edit was lost")
		}
		// A photo Graph keeps refusing is given up after its tries and not tried again.
		_, refused := onGraph("Ph", "Refused", nil)
		for range serverAttempts {
			h.graph.FailNextPhoto(423)
		}
		h.must(h.store.UpdateContactAndPhoto(h.ctx, refused.ID, refused.Details, jpeg))
		puts := len(h.requests(http.MethodPut))
		for range serverAttempts {
			_ = s.RunChanges(h.ctx)
			pass(10 * time.Minute)
		}
		if waiting, err := h.store.PhotosToSend(h.ctx, h.account.ID); err != nil || len(waiting) != 0 || len(h.requests(http.MethodPut))-puts != serverAttempts {
			t.Fatalf("%d puts, %d waiting", len(h.requests(http.MethodPut))-puts, len(waiting))
		}
		_ = s.RunChanges(h.ctx)
		if len(h.requests(http.MethodPut))-puts != serverAttempts {
			t.Error("tried again")
		}
		// A photo Graph refused is the owner's still: a card opening keeps it, the contact shows as failed, and Try again sends it.
		id4, kept := onGraph("Ph", "Kept", nil)
		h.graph.SetPhoto(id4, tinyJPEG(t))
		h.graph.FailNextPhoto(400)
		h.must(h.store.UpdateContactAndPhoto(h.ctx, kept.ID, kept.Details, jpeg))
		_ = s.RunChanges(h.ctx)
		s.FetchPhoto(h.ctx, kept.ID)
		failed := named("Ph Kept")
		if !bytes.Equal(failed.Photo, jpeg) || !failed.ChangeFailed || !failed.PhotoFailed {
			t.Fatalf("failed %+v", failed)
		}
		h.must(h.store.RetryFailedPhoto(h.ctx, kept.ID))
		h.must(s.RunChanges(h.ctx))
		if got, _ := h.graph.Photo(id4); !bytes.Equal(got, jpeg) || named("Ph Kept").ChangeFailed || named("Ph Kept").PhotoFailed {
			t.Error("the photo did not go on a retry")
		}
	}) {
		return
	}

	if !t.Run("a photo waits out a conflict and a failed edit, is dropped with them on a discard, is sent again after a given-up one on an edit, and Graph's own photo is read when the card opens", func(t *testing.T) {
		id1, conflict := onGraph("Wt", "Conflict", nil)
		mine := []byte{0xFF, 0xD8, 0xFF, 0xE0, 8}
		h.must(h.store.UpdateContactAndPhoto(h.ctx, conflict.ID, model.ContactDetails{GivenName: "Wt", FamilyName: "Mine"}, mine))
		h.graph.Edit(id1, "surname", "Theirs")
		puts := len(h.requests(http.MethodPut))
		h.must(s.RunChanges(h.ctx))
		if named("Wt Theirs").Conflict == nil || len(h.requests(http.MethodPut)) != puts {
			t.Fatal("no conflict, or the photo went")
		}
		h.must(h.store.ApplyContactConflictAgain(h.ctx, conflict.ID))
		h.must(s.RunChanges(h.ctx))
		if got, _ := h.graph.Photo(id1); !bytes.Equal(got, mine) {
			t.Error("the photo did not go after Apply again")
		}
		id2, dropped := onGraph("Wt", "Dropped", nil)
		h.must(h.store.UpdateContactAndPhoto(h.ctx, dropped.ID, model.ContactDetails{GivenName: "Wt", FamilyName: "Mine"}, ownPhoto))
		h.graph.Edit(id2, "surname", "Theirs2")
		h.must(s.RunChanges(h.ctx))
		h.must(h.store.DiscardContactConflict(h.ctx, dropped.ID))
		puts = len(h.requests(http.MethodPut))
		h.must(s.RunChanges(h.ctx))
		if waiting, err := h.store.PhotosToSend(h.ctx, h.account.ID); err != nil || len(waiting) != 0 || len(h.requests(http.MethodPut)) != puts {
			t.Errorf("the photo of a discarded conflict waits (%v)", err)
		}
		if _, ok := h.graph.Photo(id2); ok {
			t.Error("the dropped photo went")
		}
		id3, failedEdit := onGraph("Wt", "Failed", nil)
		h.must(h.store.UpdateContactAndPhoto(h.ctx, failedEdit.ID, model.ContactDetails{GivenName: "Wt", FamilyName: "Bad"}, ownPhoto))
		h.graph.FailNext(400)
		puts = len(h.requests(http.MethodPut))
		h.must(s.RunChanges(h.ctx))
		if !named("Wt Bad").ChangeFailed || len(h.requests(http.MethodPut)) != puts {
			t.Fatal("not failed, or the photo went")
		}
		h.must(DiscardFailedChange(h.ctx, h.store, failedEdit.ID))
		h.must(s.RunChanges(h.ctx))
		if _, ok := h.graph.Photo(id3); ok || named("Wt Failed").Details.FamilyName != "Failed" {
			t.Error("the photo went, or Graph's version did not come back")
		}
		// An edit after a given-up photo sends the photo again with it.
		id4, given := onGraph("Wt", "Given", nil)
		h.graph.FailNextPhoto(400)
		h.must(h.store.UpdateContactAndPhoto(h.ctx, given.ID, given.Details, mine))
		_ = s.RunChanges(h.ctx)
		if !named("Wt Given").PhotoFailed {
			t.Fatal("not given up")
		}
		h.must(h.store.UpdateContact(h.ctx, given.ID, model.ContactDetails{GivenName: "Wt", FamilyName: "Björk"}))
		if named("Wt Björk").PhotoFailed {
			t.Fatal("still failed after an edit")
		}
		h.must(s.RunChanges(h.ctx))
		if got, _ := h.graph.Photo(id4); !bytes.Equal(got, mine) || serverField(id4, "surname") != "Björk" {
			t.Error("not sent")
		}
		// A photo whose re-read failed is not put again; Graph's photo is read when the card opens.
		_, reread := onGraph("Wt", "Reread", nil)
		h.graph.MalformNextReadAfterPhoto()
		puts = len(h.requests(http.MethodPut))
		h.must(h.store.UpdateContactAndPhoto(h.ctx, reread.ID, reread.Details, ownPhoto))
		_ = s.RunChanges(h.ctx)
		_ = s.RunChanges(h.ctx)
		if n := len(h.requests(http.MethodPut)) - puts; n != 1 {
			t.Fatalf("%d puts", n)
		}
		h.must(s.Sync(h.ctx))
		d := named("Wt Reread").Details
		d.GivenName = "Bosse"
		h.must(h.store.UpdateContact(h.ctx, reread.ID, d))
		h.must(s.RunChanges(h.ctx))
		if after := named("Bosse Reread"); after.Conflict != nil || after.ChangeFailed {
			t.Errorf("the next sync did not take the new tag: %+v", after)
		}
		id5 := h.graph.Put(graphJSON(map[string]any{"givenName": "Wt", "surname": "Opens"}), "")
		theirs := tinyJPEG(t)
		h.graph.SetPhoto(id5, theirs)
		h.must(s.Sync(h.ctx))
		opens := named("Wt Opens")
		if opens.Photo != nil {
			t.Fatal("read with the listing")
		}
		s.FetchPhoto(h.ctx, opens.ID)
		if !bytes.Equal(named("Wt Opens").Photo, theirs) {
			t.Error("not read when the card opened")
		}
	}) {
		return
	}

	if !t.Run("the owner's change sent by a sync nobody waits for is not spaced", func(t *testing.T) {
		_, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Unspaced", FamilyName: "Own"}, nil, h.defaultBook())
		h.must(err)
		sent := &writes{}
		behind := NewGraphSyncer(GraphConfig{Account: h.account, Store: h.store, Accounts: h.service, Base: h.graph.URL,
			Now: h.clock.now, HTTP: &http.Client{Transport: sent}})
		h.must(behind.Sync(retry.Paced(h.ctx)))
		if sent, spaced := sent.counted(); sent == 0 || spaced != 0 {
			t.Errorf("the owner's change: %d writes, %d of them spaced", sent, spaced)
		}
	}) {
		return
	}

	t.Run("the mapping folds what Graph cannot hold, a 401 renews only the Graph token, a failed renewal is no sign-in, a second 401 needs one, and an account not over Graph is left alone", func(t *testing.T) {
		details := model.ContactDetails{GivenName: "Maja", FamilyName: "Ek", DisplayName: "Maja Ek", Organization: "Ek AB", Note: "Note",
			Emails:    []model.Labeled{{Label: "other", Value: "a@example.org"}, {Label: "other", Value: "b@example.org"}},
			Phones:    []model.Labeled{{Label: "mobile", Value: "1"}, {Label: "work", Value: "2"}, {Label: "work", Value: "3"}, {Label: "home", Value: "4"}},
			Addresses: []model.PostalAddress{{Label: "home", Street: "S", Locality: "L", Region: "R", PostalCode: "P", Country: "C"}, {Label: "work", Locality: "W"}}}
		if got := GraphDetails(GraphFields(details)); !got.Equal(details) {
			t.Errorf("round trip %+v", got)
		}
		f := GraphFields(model.ContactDetails{
			Emails:    []model.Labeled{{Value: "a@example.org"}, {Value: ""}, {Value: "b@example.org"}, {Value: "c@example.org"}, {Value: "d@example.org"}},
			Phones:    []model.Labeled{{Label: "cell", Value: "1"}, {Label: "mobile", Value: "2"}, {Label: "fax", Value: "3"}, {Label: "home", Value: "4"}, {Label: "home"}},
			Addresses: []model.PostalAddress{{Label: "home", Locality: "A"}, {Label: "home", Locality: "B"}, {Label: "x", Locality: "C"}, {Label: "y", Locality: "D"}, {Label: "work", Locality: "E"}}})
		if !slices.Equal(f.Emails, []string{"a@example.org", "b@example.org", "c@example.org"}) || f.MobilePhone != "1" ||
			!slices.Equal(f.BusinessPhones, []string{"2", "3"}) || !slices.Equal(f.HomePhones, []string{"4"}) ||
			f.Home == nil || f.Home.City != "A" || f.Other == nil || f.Other.City != "C" || f.Business == nil || f.Business.City != "E" {
			t.Errorf("folded %+v", f)
		}
		held := graphJSON(map[string]any{"id": "c1", "@odata.etag": `W/"1"`, "givenName": "Bo", "surname": "Berg",
			"emailAddresses": []any{map[string]any{"address": "bo@example.org"}}})
		if d, photo, ok := ServerVersion(held); !ok || photo != nil || d.FamilyName != "Berg" || len(d.Emails) != 1 {
			t.Errorf("server version %v %+v", ok, d)
		}
		if _, _, ok := ServerVersion([]byte(`{"id":"c1"}`)); ok {
			t.Error("JSON without an ETag read as a contact")
		}

		plain := h.account
		plain.Auth, plain.CalendarVia, plain.ContactsVia = model.AuthPassword, model.CalendarViaCalDAV, model.ContactsViaCardDAV
		requests := len(h.graph.Requests())
		h.must(h.syncerOf(plain).Sync(h.ctx))
		if n := len(h.graph.Requests()) - requests; n != 0 {
			t.Errorf("%d requests for an account not over Graph", n)
		}
		before := h.oauth.Requests()
		h.graph.FailNext(401)
		h.must(s.Sync(h.ctx))
		if h.oauth.Requests() == before {
			t.Error("a 401 did not renew the token")
		}
		h.graph.FailNext(401)
		for range lastingPost(503) {
			h.oauth.Script(httpserver.Response{Status: 503})
		}
		var se *SyncError
		if err := s.Sync(h.ctx); !errors.As(err, &se) || se.Code() != "graph.net" || failure.Of(se) != model.FailurePassing {
			t.Fatalf("renewal trouble: %v", err)
		}
		h.graph.SetAcceptedTokens([]string{})
		if err := h.syncer().Sync(h.ctx); !errors.Is(err, &SyncError{Kind: KindNeedsSignIn}) {
			t.Errorf("a second 401: %v", err)
		}
	})

}

// serverFieldOrNil is the contact Graph holds under id, if it does.
func serverFieldOrNil(h *graphHarness, id string) (map[string]any, bool) {
	for _, c := range h.serverContacts() {
		if c["id"] == id {
			return c, true
		}
	}
	return nil, false
}
