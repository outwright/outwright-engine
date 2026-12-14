// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// GraphContactQueueTests: the owner's changes sent to Graph.

func (h *graphHarness) serverContacts() []map[string]any {
	h.t.Helper()
	var out []map[string]any
	for _, data := range h.graph.ContactsJSON("") {
		var m map[string]any
		h.must(json.Unmarshal(data, &m))
		out = append(out, m)
	}
	return out
}

func (h *graphHarness) firstServer(key string) any {
	h.t.Helper()
	all := h.serverContacts()
	if len(all) == 0 {
		h.t.Fatal("no contact on Graph")
	}
	return all[0][key]
}

func (h *graphHarness) defaultBook() model.AddressBookID {
	h.t.Helper()
	books, err := h.store.AddressBooks(h.ctx, h.account.ID)
	h.must(err)
	for _, b := range books {
		if b.Href == "me" {
			return b.ID
		}
	}
	h.t.Fatal("no default book")
	return 0
}

func (h *graphHarness) pendingCount() int {
	h.t.Helper()
	p, err := h.store.PendingContactChanges(h.ctx, h.account.ID)
	h.must(err)
	return len(p)
}

func (h *graphHarness) requests(method string) []graphserver.Request {
	var out []graphserver.Request
	for _, r := range h.graph.Requests() {
		if r.Method == method {
			out = append(out, r)
		}
	}
	return out
}

// synced is a syncer that has synced Bo Berg once; his id on Graph.
func (h *graphHarness) syncedBo() (*GraphSyncer, string) {
	h.t.Helper()
	id := h.graph.Put(graphJSON(map[string]any{"givenName": "Bo", "surname": "Berg"}), "")
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	return s, id
}

var ownPhoto = []byte{0xFF, 0xD8, 0xFF, 0xE0, 9}

// tinyJPEG is a real JPEG of 4 by 4 pixels: what is read as a photo must read as a picture.
func tinyJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{R: 200, A: 255})
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestANewContactIsPostedToGraph(t *testing.T) {
	h := withGraphContacts(t)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	_, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Ny", FamilyName: "Person",
		Emails: []model.Labeled{{Label: "other", Value: "ny@example.org"}}}, nil, h.defaultBook())
	h.must(err)
	h.must(s.RunChanges(h.ctx))
	made := h.serverContacts()
	if len(made) != 1 || made[0]["surname"] != "Person" {
		t.Fatalf("made %v", made)
	}
	tags, err := h.store.RemoteContactETags(h.ctx, h.only().AddressBookID)
	h.must(err)
	if h.pendingCount() != 0 || len(tags) != 1 {
		t.Errorf("%d pending, %d held", h.pendingCount(), len(tags))
	}
}

func TestALostGraphCreateAnswerMakesNoDuplicate(t *testing.T) {
	h := withGraphContacts(t)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	_, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Once", FamilyName: "Only"}, nil, h.defaultBook())
	h.must(err)
	h.graph.DropAnswerOfNextPost()
	_ = s.RunChanges(h.ctx)
	h.must(s.Sync(h.ctx))
	h.must(s.Sync(h.ctx))
	if len(h.serverContacts()) != 1 || len(h.all()) != 1 || h.pendingCount() != 0 {
		t.Errorf("%d on Graph, %d here, %d pending", len(h.serverContacts()), len(h.all()), h.pendingCount())
	}
}

func TestAGraphEditIsPatchedWithIfMatch(t *testing.T) {
	h := withGraphContacts(t)
	s, _ := h.syncedBo()
	h.must(h.store.UpdateContact(h.ctx, h.only().ID, model.ContactDetails{GivenName: "Bo", FamilyName: "Björk"}))
	h.must(s.RunChanges(h.ctx))
	patches := h.requests(http.MethodPatch)
	if len(patches) == 0 || patches[len(patches)-1].Header.Get("If-Match") != `W/"1"` {
		t.Fatalf("patches %v", patches)
	}
	if h.firstServer("surname") != "Björk" || h.pendingCount() != 0 {
		t.Error("not sent")
	}
}

func TestAStaleGraphEditKeepsBothVersions(t *testing.T) {
	h := withGraphContacts(t)
	s, id := h.syncedBo()
	h.must(h.store.UpdateContact(h.ctx, h.only().ID, model.ContactDetails{GivenName: "Bo", FamilyName: "Mine"}))
	h.graph.Edit(id, "surname", "Theirs")
	h.must(s.RunChanges(h.ctx))
	c := h.only()
	if c.Details.FamilyName != "Theirs" || c.Conflict == nil || c.Conflict.FamilyName != "Mine" {
		t.Errorf("contact %+v", c)
	}
}

func TestAnEditOfAContactGoneFromGraphFails(t *testing.T) {
	h := withGraphContacts(t)
	s, id := h.syncedBo()
	h.must(h.store.UpdateContact(h.ctx, h.only().ID, model.ContactDetails{GivenName: "Bo", FamilyName: "Late"}))
	h.graph.Remove(id)
	h.must(s.RunChanges(h.ctx))
	if !h.only().ChangeFailed {
		t.Error("not failed")
	}
}

func TestAGraphDeleteIsSent(t *testing.T) {
	h := withGraphContacts(t)
	s, _ := h.syncedBo()
	h.must(h.store.DeleteContact(h.ctx, h.only().ID))
	h.must(s.RunChanges(h.ctx))
	if len(h.serverContacts()) != 0 || len(h.all()) != 0 {
		t.Error("still there")
	}
}

// A contact held without an ETag is still deleted on Graph, without If-Match.
func TestAGraphDeleteWithoutAnETagIsSent(t *testing.T) {
	h := withGraphContacts(t)
	s, _ := h.syncedBo()
	id := h.only().ID
	h.must(h.store.UpdateContact(h.ctx, id, model.ContactDetails{GivenName: "No", FamilyName: "Tag"}))
	p, err := h.store.PendingContactChanges(h.ctx, h.account.ID)
	h.must(err)
	h.must(h.store.ContactChangeDone(h.ctx, id, storeDone(p[0].Href, p[0].Revision)))
	h.must(h.store.DeleteContact(h.ctx, id))
	h.must(s.RunChanges(h.ctx))
	deletes := h.requests(http.MethodDelete)
	if len(h.serverContacts()) != 0 || len(deletes) == 0 || deletes[len(deletes)-1].Header.Get("If-Match") != "" {
		t.Errorf("%d left, deletes %v", len(h.serverContacts()), deletes)
	}
}

func TestADeleteOfAContactGoneFromGraphIsDone(t *testing.T) {
	h := withGraphContacts(t)
	s, id := h.syncedBo()
	h.must(h.store.DeleteContact(h.ctx, h.only().ID))
	h.graph.Remove(id)
	h.must(s.RunChanges(h.ctx))
	if h.pendingCount() != 0 {
		t.Error("still queued")
	}
}

func TestAGraphRefusalFailsTheChangeForGood(t *testing.T) {
	h := withGraphContacts(t)
	s, _ := h.syncedBo()
	h.must(h.store.UpdateContact(h.ctx, h.only().ID, model.ContactDetails{GivenName: "Bo", FamilyName: "Bad"}))
	h.graph.FailNext(400)
	h.must(s.RunChanges(h.ctx))
	if !h.only().ChangeFailed || h.pendingCount() != 0 {
		t.Error("not failed")
	}
}

func TestGraphThrottlingStopsTheQueueWithoutCounting(t *testing.T) {
	h := withGraphContacts(t)
	s, _ := h.syncedBo()
	bo := h.only()
	h.must(h.store.UpdateContact(h.ctx, bo.ID, model.ContactDetails{GivenName: "Bo", FamilyName: "Later"}))
	for range lasting(429) {
		h.graph.FailNext(429)
	}
	err := s.RunChanges(h.ctx)
	var se *SyncError
	if !errors.As(err, &se) || se.Code() != "graph.throttled" {
		t.Fatalf("err = %v", err)
	}
	attempts, aerr := h.store.ContactChangeAttempted(h.ctx, bo.ID, -1, time.Now(), 10*time.Minute)
	h.must(aerr)
	if h.pendingCount() != 1 || attempts != 0 {
		t.Errorf("%d pending, %d attempts", h.pendingCount(), attempts)
	}
	h.must(s.RunChanges(h.ctx))
	if h.firstServer("surname") != "Later" {
		t.Error("not sent")
	}
}

// Graph's own failure counts against the change, which fails after ten tries counted ten minutes
// apart.
func TestGraphServerTroubleFailsAChangeAfterTenTries(t *testing.T) {
	h := withGraphContacts(t)
	s, _ := h.syncedBo()
	h.must(h.store.UpdateContact(h.ctx, h.only().ID, model.ContactDetails{GivenName: "Bo", FamilyName: "Stuck"}))
	for range serverAttempts {
		h.graph.FailNext(423)
		_ = s.RunChanges(h.ctx)
		h.clock.offset.Add(int64(10 * time.Minute))
	}
	if !h.only().ChangeFailed || h.pendingCount() != 0 {
		t.Error("not failed after ten tries")
	}
}

func TestUnshownGraphPropertiesSurviveAnEdit(t *testing.T) {
	h := withGraphContacts(t)
	h.graph.Put(graphJSON(map[string]any{"givenName": "Bo", "surname": "Berg", "nickName": "Bosse"}), "")
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	h.must(h.store.UpdateContact(h.ctx, h.only().ID, model.ContactDetails{GivenName: "Bo", FamilyName: "Björk"}))
	h.must(s.RunChanges(h.ctx))
	if h.firstServer("nickName") != "Bosse" {
		t.Error("nickname lost")
	}
}

func TestAJobTitleGoesBothWays(t *testing.T) {
	h := withGraphContacts(t)
	h.graph.Put(graphJSON(map[string]any{"givenName": "Bo", "surname": "Berg", "jobTitle": "Chief"}), "")
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	d := h.only().Details
	if d.Title != "Chief" {
		t.Fatalf("title %q", d.Title)
	}
	d.Title = "Cook"
	h.must(h.store.UpdateContact(h.ctx, h.only().ID, d))
	h.must(s.RunChanges(h.ctx))
	if h.firstServer("jobTitle") != "Cook" {
		t.Error("not sent")
	}
}

func TestAPhotoGivenInTheAppGoesToGraph(t *testing.T) {
	h := withGraphContacts(t)
	s, id := h.syncedBo()
	bo := h.only()
	h.must(h.store.UpdateContactAndPhoto(h.ctx, bo.ID, bo.Details, ownPhoto))
	h.must(s.RunChanges(h.ctx))
	if got, _ := h.graph.Photo(id); !bytes.Equal(got, ownPhoto) {
		t.Fatal("the photo did not go")
	}
	h.must(s.Sync(h.ctx))
	if !bytes.Equal(h.only().Photo, ownPhoto) {
		t.Error("a sync of the contact lost the photo")
	}
	_, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Ny"}, ownPhoto, h.defaultBook())
	h.must(err)
	h.must(s.RunChanges(h.ctx))
	var newID string
	for _, c := range h.serverContacts() {
		if c["givenName"] == "Ny" {
			newID, _ = c["id"].(string)
		}
	}
	if got, _ := h.graph.Photo(newID); newID == "" || !bytes.Equal(got, ownPhoto) {
		t.Error("a new contact's photo did not go")
	}
}

func TestAnEditAfterAPhotoUploadIsNoConflict(t *testing.T) {
	h := withGraphContacts(t)
	s, id := h.syncedBo()
	bo := h.only()
	h.must(h.store.UpdateContactAndPhoto(h.ctx, bo.ID, bo.Details, ownPhoto))
	h.must(s.RunChanges(h.ctx))
	d := h.only().Details
	d.FamilyName = "Björk"
	h.must(h.store.UpdateContact(h.ctx, bo.ID, d))
	h.must(s.RunChanges(h.ctx))
	after := h.only()
	if after.Conflict != nil || after.ChangeFailed || h.firstServer("surname") != "Björk" {
		t.Errorf("after %+v", after)
	}
	if got, _ := h.graph.Photo(id); !bytes.Equal(got, ownPhoto) {
		t.Error("photo lost")
	}
}

func TestAFailedPhotoUploadIsTriedAgainAlone(t *testing.T) {
	h := withGraphContacts(t)
	s, id := h.syncedBo()
	bo := h.only()
	h.graph.FailNextPhoto(500)
	h.must(h.store.UpdateContactAndPhoto(h.ctx, bo.ID, bo.Details, ownPhoto))
	_ = s.RunChanges(h.ctx)
	if _, ok := h.graph.Photo(id); ok {
		t.Fatal("the failed photo is there")
	}
	before := len(h.graph.Requests())
	h.must(s.RunChanges(h.ctx))
	for _, r := range h.graph.Requests()[before:] {
		if r.Method == http.MethodPatch {
			t.Error("the fields went again")
		}
	}
	waiting, err := h.store.PhotosToSend(h.ctx, h.account.ID)
	h.must(err)
	after := h.only()
	if got, _ := h.graph.Photo(id); !bytes.Equal(got, ownPhoto) || after.Conflict != nil || after.ChangeFailed || len(waiting) != 0 {
		t.Errorf("after %+v, %d waiting", after, len(waiting))
	}
}

func TestAServerEditDuringThePhotoUploadIsNotLost(t *testing.T) {
	h := withGraphContacts(t)
	s, _ := h.syncedBo()
	bo := h.only()
	h.graph.EditAfterNextPhoto("surname", "Elsewhere")
	h.must(h.store.UpdateContactAndPhoto(h.ctx, bo.ID, bo.Details, ownPhoto))
	h.must(s.RunChanges(h.ctx))
	h.must(s.Sync(h.ctx))
	if h.only().Details.FamilyName != "Elsewhere" || h.firstServer("surname") != "Elsewhere" {
		t.Error("the other client's edit was lost")
	}
}

func TestAPhotoThatKeepsFailingIsGivenUp(t *testing.T) {
	h := withGraphContacts(t)
	s, _ := h.syncedBo()
	bo := h.only()
	for range serverAttempts + 5 {
		h.graph.FailNextPhoto(423)
	}
	h.must(h.store.UpdateContactAndPhoto(h.ctx, bo.ID, bo.Details, ownPhoto))
	for range serverAttempts {
		_ = s.RunChanges(h.ctx)
		h.clock.offset.Add(int64(10 * time.Minute))
	}
	waiting, err := h.store.PhotosToSend(h.ctx, h.account.ID)
	h.must(err)
	puts := len(h.requests(http.MethodPut))
	if len(waiting) != 0 || puts != serverAttempts {
		t.Fatalf("%d waiting, %d puts", len(waiting), puts)
	}
	_ = s.RunChanges(h.ctx)
	if len(h.requests(http.MethodPut)) != puts {
		t.Error("tried again")
	}
}

// A photo Graph refused is the owner's still: a card opening doesn't put Graph's photo over it,
// the contact shows as failed, and Try again sends it.
func TestAGivenUpPhotoIsKeptAndCanBeTriedAgain(t *testing.T) {
	h := withGraphContacts(t)
	id := h.graph.Put(graphJSON(map[string]any{"givenName": "Bo", "surname": "Berg"}), "")
	h.graph.SetPhoto(id, tinyJPEG(t))
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	bo := h.only()
	mine := []byte{0xFF, 0xD8, 0xFF, 0xE0, 7}
	h.graph.FailNextPhoto(400)
	h.must(h.store.UpdateContactAndPhoto(h.ctx, bo.ID, bo.Details, mine))
	_ = s.RunChanges(h.ctx)
	s.FetchPhoto(h.ctx, bo.ID)
	failed := h.only()
	if !bytes.Equal(failed.Photo, mine) || !failed.ChangeFailed || !failed.PhotoFailed {
		t.Fatalf("failed %+v", failed)
	}
	h.must(h.store.RetryFailedPhoto(h.ctx, bo.ID))
	h.must(s.RunChanges(h.ctx))
	sent := h.only()
	if got, _ := h.graph.Photo(id); !bytes.Equal(got, mine) || sent.ChangeFailed || sent.PhotoFailed {
		t.Errorf("sent %+v", sent)
	}
}

// Discarding a photo Graph refused takes Graph's photo back.
func TestDiscardingAGivenUpPhotoTakesGraphs(t *testing.T) {
	h := withGraphContacts(t)
	id := h.graph.Put(graphJSON(map[string]any{"givenName": "Bo", "surname": "Berg"}), "")
	theirs := tinyJPEG(t)
	h.graph.SetPhoto(id, theirs)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	bo := h.only()
	h.graph.FailNextPhoto(400)
	h.must(h.store.UpdateContactAndPhoto(h.ctx, bo.ID, bo.Details, []byte{0xFF, 0xD8, 0xFF, 0xE0, 7}))
	_ = s.RunChanges(h.ctx)
	h.must(DiscardFailedChange(h.ctx, h.store, bo.ID))
	s.FetchPhoto(h.ctx, bo.ID)
	after := h.only()
	waiting, err := h.store.PhotosToSend(h.ctx, h.account.ID)
	h.must(err)
	if !bytes.Equal(after.Photo, theirs) || after.ChangeFailed || after.PhotoFailed || len(waiting) != 0 {
		t.Errorf("after %+v, %d waiting", after, len(waiting))
	}
}

// A photo waits while the field change it came with is held as a conflict: Apply again sends
// both.
func TestAPhotoWaitsOutAConflictAndGoesOnApplyAgain(t *testing.T) {
	h := withGraphContacts(t)
	s, id := h.syncedBo()
	bo := h.only()
	mine := []byte{0xFF, 0xD8, 0xFF, 0xE0, 7}
	h.must(h.store.UpdateContactAndPhoto(h.ctx, bo.ID, model.ContactDetails{GivenName: "Bo", FamilyName: "Mine"}, mine))
	h.graph.Edit(id, "surname", "Theirs")
	h.must(s.RunChanges(h.ctx))
	if h.only().Conflict == nil || len(h.requests(http.MethodPut)) != 0 {
		t.Fatal("no conflict, or the photo went")
	}
	h.must(h.store.ApplyContactConflictAgain(h.ctx, bo.ID))
	h.must(s.RunChanges(h.ctx))
	if got, _ := h.graph.Photo(id); !bytes.Equal(got, mine) || !bytes.Equal(h.only().Photo, mine) {
		t.Error("the photo did not go")
	}
}

// Discarding a conflict drops the photo that came with the change: it never reaches Graph.
func TestDiscardingAConflictDropsItsPhoto(t *testing.T) {
	h := withGraphContacts(t)
	s, id := h.syncedBo()
	bo := h.only()
	h.must(h.store.UpdateContactAndPhoto(h.ctx, bo.ID, model.ContactDetails{GivenName: "Bo", FamilyName: "Mine"}, ownPhoto))
	h.graph.Edit(id, "surname", "Theirs")
	h.must(s.RunChanges(h.ctx))
	h.must(h.store.DiscardContactConflict(h.ctx, bo.ID))
	h.must(s.RunChanges(h.ctx))
	waiting, err := h.store.PhotosToSend(h.ctx, h.account.ID)
	h.must(err)
	if _, ok := h.graph.Photo(id); ok || len(h.requests(http.MethodPut)) != 0 || len(waiting) != 0 {
		t.Error("the photo went or waits")
	}
}

// A photo waits while the field change it came with has failed: Discard drops it unsent.
func TestAPhotoBehindAFailedEditWaitsAndDiscardDropsIt(t *testing.T) {
	h := withGraphContacts(t)
	s, id := h.syncedBo()
	bo := h.only()
	h.must(h.store.UpdateContactAndPhoto(h.ctx, bo.ID, model.ContactDetails{GivenName: "Bo", FamilyName: "Bad"}, ownPhoto))
	h.graph.FailNext(400)
	h.must(s.RunChanges(h.ctx))
	if !h.only().ChangeFailed || len(h.requests(http.MethodPut)) != 0 {
		t.Fatal("not failed, or the photo went")
	}
	h.must(DiscardFailedChange(h.ctx, h.store, bo.ID))
	h.must(s.RunChanges(h.ctx))
	if _, ok := h.graph.Photo(id); ok || len(h.requests(http.MethodPut)) != 0 {
		t.Error("the photo went")
	}
}

// An edit after a photo was given up sends the photo again with it.
func TestAnEditAfterAGivenUpPhotoSendsItAgain(t *testing.T) {
	h := withGraphContacts(t)
	s, id := h.syncedBo()
	bo := h.only()
	mine := []byte{0xFF, 0xD8, 0xFF, 0xE0, 7}
	h.graph.FailNextPhoto(400)
	h.must(h.store.UpdateContactAndPhoto(h.ctx, bo.ID, bo.Details, mine))
	_ = s.RunChanges(h.ctx)
	if !h.only().PhotoFailed {
		t.Fatal("not given up")
	}
	h.must(h.store.UpdateContact(h.ctx, bo.ID, model.ContactDetails{GivenName: "Bo", FamilyName: "Björk"}))
	if h.only().PhotoFailed {
		t.Fatal("still failed after an edit")
	}
	h.must(s.RunChanges(h.ctx))
	if got, _ := h.graph.Photo(id); !bytes.Equal(got, mine) || h.firstServer("surname") != "Björk" {
		t.Error("not sent")
	}
}

func TestAPhotoWhoseReReadFailsIsNotPutAgain(t *testing.T) {
	h := withGraphContacts(t)
	s, _ := h.syncedBo()
	bo := h.only()
	h.graph.MalformNextReadAfterPhoto()
	h.must(h.store.UpdateContactAndPhoto(h.ctx, bo.ID, bo.Details, ownPhoto))
	_ = s.RunChanges(h.ctx)
	_ = s.RunChanges(h.ctx)
	if n := len(h.requests(http.MethodPut)); n != 1 {
		t.Fatalf("%d puts", n)
	}
	h.must(s.Sync(h.ctx))
	d := h.only().Details
	d.GivenName = "Bosse"
	h.must(h.store.UpdateContact(h.ctx, bo.ID, d))
	h.must(s.RunChanges(h.ctx))
	if after := h.only(); after.Conflict != nil || after.ChangeFailed {
		t.Errorf("the next sync did not take the new tag: %+v", after)
	}
}

func TestGraphsPhotoIsReadWhenTheCardOpens(t *testing.T) {
	h := withGraphContacts(t)
	id := h.graph.Put(graphJSON(map[string]any{"givenName": "Bo", "surname": "Berg"}), "")
	photo := tinyJPEG(t)
	h.graph.SetPhoto(id, photo)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	if h.only().Photo != nil {
		t.Fatal("read with the listing")
	}
	s.FetchPhoto(h.ctx, h.only().ID)
	if !bytes.Equal(h.only().Photo, photo) || h.pendingCount() != 0 {
		t.Error("not read, or sent back")
	}
}

func TestDiscardingAFailedGraphEditRestoresGraphsVersion(t *testing.T) {
	h := withGraphContacts(t)
	s, _ := h.syncedBo()
	bo := h.only()
	h.must(h.store.UpdateContact(h.ctx, bo.ID, model.ContactDetails{GivenName: "Bo", FamilyName: "Bad"}))
	h.graph.FailNext(400)
	h.must(s.RunChanges(h.ctx))
	h.must(DiscardFailedChange(h.ctx, h.store, bo.ID))
	if h.only().Details.FamilyName != "Berg" {
		t.Error("Graph's version did not come back")
	}
}

// A 429, then a 401 on a token renewed a moment ago: Graph renews it once and goes on; the edit
// reaches Graph on the next sync and the account is never asked to sign in again.
func TestThrottlingThenARefusedGraphTokenIsSurvived(t *testing.T) {
	h := withGraphContacts(t)
	s, _ := h.syncedBo()
	h.must(h.store.UpdateContact(h.ctx, h.only().ID, model.ContactDetails{GivenName: "Bo", FamilyName: "Through"}))
	for range lasting(429) {
		h.graph.FailNext(429)
	}
	h.graph.FailNext(401)
	var se *SyncError
	if err := s.Sync(h.ctx); !errors.As(err, &se) || se.Code() != "graph.throttled" {
		t.Fatalf("err = %v", err)
	}
	before := h.oauth.Requests()
	h.must(s.Sync(h.ctx))
	if h.oauth.Requests() != before+1 || h.firstServer("surname") != "Through" {
		t.Errorf("%d renewals", h.oauth.Requests()-before)
	}
}

// Graph's name for an address (Outlook shows it) is kept when the contact is edited.
func TestAddressNamesSurviveAGraphEdit(t *testing.T) {
	h := withGraphContacts(t)
	h.graph.Put(graphJSON(map[string]any{"givenName": "Bo", "surname": "Berg",
		"emailAddresses": []any{map[string]any{"name": "Bo at work", "address": "bo@example.org"}}}), "")
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	d := h.only().Details
	d.FamilyName = "Björk"
	h.must(h.store.UpdateContact(h.ctx, h.only().ID, d))
	h.must(s.RunChanges(h.ctx))
	emails, _ := h.firstServer("emailAddresses").([]any)
	first, _ := emails[0].(map[string]any)
	if len(emails) != 1 || first["name"] != "Bo at work" || first["address"] != "bo@example.org" {
		t.Errorf("emails %v", emails)
	}
}

// A note longer than the app holds is written back whole when the owner didn't touch it.
func TestALongNoteSurvivesAnEditElsewhere(t *testing.T) {
	h := withGraphContacts(t)
	long := strings.Repeat("Lund ", 20_000)
	h.graph.Put(graphJSON(map[string]any{"givenName": "Bo", "surname": "Berg", "personalNotes": long}), "")
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	d := h.only().Details
	d.FamilyName = "Björk"
	h.must(h.store.UpdateContact(h.ctx, h.only().ID, d))
	h.must(s.RunChanges(h.ctx))
	if h.firstServer("surname") != "Björk" || h.firstServer("personalNotes") != long {
		t.Error("the note was cut")
	}
}

// storeDone records a change as done with no ETag held (a contact the server gave none for).
func storeDone(href string, revision int) store.ContactDone {
	return store.ContactDone{Href: href, VCard: []byte{}, Revision: revision}
}
