// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

const contactCreateID = "6f1c2c8e-0b6a-4c52-9a6e-3d2f4f0e9b11"

func TestFoldersListTheDefaultFirst(t *testing.T) {
	server, client, _ := withGraph(t)
	family := server.AddFolder("Family")
	folders, err := client.Folders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Folder{{Path: "me", Name: "Contacts"}, {Path: "me/contactFolders/" + family, Name: "Family"}}
	if !reflect.DeepEqual(folders, want) {
		t.Errorf("got %v", folders)
	}
}

func TestContactsAreReadWithTheirETag(t *testing.T) {
	server, client, _ := withGraph(t)
	id := server.Put(jsonOf(t, fullContact()), "")
	found, err := client.Contacts(context.Background(), DefaultFolder)
	if err != nil || len(found) != 1 {
		t.Fatalf("%v %v", found, err)
	}
	c := found[0]
	if c.ID != id || c.ETag != `W/"1"` {
		t.Errorf("id %q etag %q", c.ID, c.ETag)
	}
	f := c.Fields
	if f.GivenName != "Maja" || f.Surname != "Ek" || f.DisplayName != "Maja Ek" || f.CompanyName != "Ek AB" ||
		f.PersonalNotes != "Met in Lund" || f.JobTitle != "Chief" || f.MobilePhone != "+46 70 111" {
		t.Errorf("fields %+v", f)
	}
	if !reflect.DeepEqual(f.Emails, []string{"maja@example.org", "ek@example.org"}) {
		t.Errorf("emails %v", f.Emails)
	}
	if f.EmailNames["maja@example.org"] != "Maja" || len(f.EmailNames) != 1 {
		t.Errorf("names %v", f.EmailNames)
	}
	if !reflect.DeepEqual(f.BusinessPhones, []string{"+46 8 222"}) || !reflect.DeepEqual(f.HomePhones, []string{"+46 8 333", "+46 8 444"}) {
		t.Errorf("phones %v %v", f.BusinessPhones, f.HomePhones)
	}
	want := &Address{Street: "Storgatan 1", City: "Lund", PostalCode: "222 22", CountryOrRegion: "Sweden"}
	if !reflect.DeepEqual(f.Home, want) || f.Business != nil || f.Other != nil {
		t.Errorf("addresses %v %v %v", f.Home, f.Business, f.Other)
	}
}

func TestContactsInAFolderAreItsOwn(t *testing.T) {
	server, client, _ := withGraph(t)
	family := server.AddFolder("Family")
	server.Put(jsonOf(t, map[string]any{"displayName": "Default"}), "")
	server.Put(jsonOf(t, map[string]any{"displayName": "Mor"}), family)
	found, err := client.Contacts(context.Background(), Folder{Path: "me/contactFolders/" + family, Name: "Family"})
	if err != nil || len(found) != 1 || found[0].Fields.DisplayName != "Mor" {
		t.Errorf("%v %v", found, err)
	}
}

func TestWrongTypesReadAsEmpty(t *testing.T) {
	data := jsonOf(t, map[string]any{
		"id": "c1", "@odata.etag": "e", "givenName": 7, "surname": nil, "emailAddresses": "nope",
		"businessPhones": []any{1, "+46 1"}, "homeAddress": map[string]any{"street": []any{"x"}}, "mobilePhone": []any{"a"},
	})
	c, ok := parseContact(data)
	if !ok {
		t.Fatal("not read")
	}
	f := c.Fields
	if f.GivenName != "" || f.Surname != "" || len(f.Emails) != 0 || f.MobilePhone != "" || f.Home != nil {
		t.Errorf("fields %+v", f)
	}
	if !reflect.DeepEqual(f.BusinessPhones, []string{"+46 1"}) {
		t.Errorf("phones %v", f.BusinessPhones)
	}
}

func TestAContactWithoutIDOrETagIsSkipped(t *testing.T) {
	page := jsonOf(t, map[string]any{"value": []any{map[string]any{"displayName": "No id"}, map[string]any{"id": "c1", "@odata.etag": "e1"}}})
	contacts, _, err := contactPage(page)
	if err != nil || len(contacts) != 1 || contacts[0].ID != "c1" {
		t.Errorf("%v %v", contacts, err)
	}
}

// Strings past the cap are cut; the full note is found again for writing back.
func TestALongNoteIsCutAndFoundInFull(t *testing.T) {
	note := strings.Repeat("é", maxString+5)
	data := jsonOf(t, map[string]any{"id": "c1", "@odata.etag": "e1", "personalNotes": note})
	f, ok := FieldsOf(data)
	if !ok || len([]rune(f.PersonalNotes)) != maxString {
		t.Fatalf("note of %d", len([]rune(f.PersonalNotes)))
	}
	if full, ok := FullNote(data, f.PersonalNotes); !ok || full != note {
		t.Error("the full note was not found")
	}
	if _, ok := FullNote(data, "other"); ok {
		t.Error("an edited note was taken for the cut one")
	}
}

func TestACreateCarriesTheMarker(t *testing.T) {
	server, client, _ := withGraph(t)
	made, err := client.Create(context.Background(), ContactFields{DisplayName: "New One", Emails: []string{"new@example.org"}}, contactCreateID, DefaultFolder)
	if err != nil || made.Fields.DisplayName != "New One" {
		t.Fatalf("%v %v", made, err)
	}
	body := object(t, lastRequest(t, server, "contacts").Body)
	props, _ := body["singleValueExtendedProperties"].([]any)
	if len(props) != 1 {
		t.Fatalf("props %v", props)
	}
	marker, _ := props[0].(map[string]any)
	if marker["id"] != CreateMarkerID || marker["value"] != contactCreateID {
		t.Errorf("marker %v", marker)
	}
}

func TestFindLooksUpTheMarker(t *testing.T) {
	server, client, _ := withGraph(t)
	server.DropAnswerOfNextPost()
	if _, err := client.Create(context.Background(), ContactFields{DisplayName: "Lost"}, contactCreateID, DefaultFolder); !errors.Is(err, ErrNet) {
		t.Fatalf("got %v", err)
	}
	found, ok, err := client.Find(context.Background(), contactCreateID, DefaultFolder)
	if err != nil || !ok || found.Fields.DisplayName != "Lost" {
		t.Fatalf("%v %v %v", found, ok, err)
	}
	if _, ok, err := client.Find(context.Background(), "00000000-0000-0000-0000-000000000000", DefaultFolder); ok || err != nil {
		t.Errorf("%v %v", ok, err)
	}
}

func TestFindRefusesAnUnsafeCreateID(t *testing.T) {
	_, client, _ := withGraph(t)
	if _, _, err := client.Find(context.Background(), "x' or 1 eq 1 or '", DefaultFolder); !errors.Is(err, ErrMalformed) {
		t.Errorf("got %v", err)
	}
}

func TestAnUpdateSendsOnlyOwnProperties(t *testing.T) {
	server, client, _ := withGraph(t)
	id := server.Put(jsonOf(t, fullContact()), "")
	updated, err := client.Update(context.Background(), id, ContactFields{GivenName: "Maja", Surname: "Berg"}, `W/"1"`)
	if err != nil || updated.Fields.Surname != "Berg" || updated.ETag != `W/"2"` {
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
}

func TestTheJobTitleIsWritten(t *testing.T) {
	server, client, _ := withGraph(t)
	id := server.Put(jsonOf(t, fullContact()), "")
	updated, err := client.Update(context.Background(), id, ContactFields{GivenName: "Maja", JobTitle: "Kock"}, `W/"1"`)
	if err != nil || updated.Fields.JobTitle != "Kock" {
		t.Errorf("%v %v", updated, err)
	}
}

func TestAPhotoIsPutAsAJPEGAndReadBack(t *testing.T) {
	server, client, _ := withGraph(t)
	id := server.Put(jsonOf(t, fullContact()), "")
	if none, err := client.Photo(context.Background(), id); none != nil || err != nil {
		t.Fatalf("none yet: %v %v", none, err)
	}
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 1, 2, 3}
	if err := client.SetPhoto(context.Background(), id, jpeg); err != nil {
		t.Fatal(err)
	}
	all := server.Requests()
	put := all[len(all)-1]
	if put.Method != "PUT" || !strings.HasSuffix(put.Path, "/me/contacts/"+id+"/photo/$value") ||
		put.Header.Get("Content-Type") != "image/jpeg" || !bytes.Equal(put.Body, jpeg) {
		t.Errorf("put %+v", put)
	}
	if read, err := client.Photo(context.Background(), id); err != nil || !bytes.Equal(read, jpeg) {
		t.Errorf("%v %v", read, err)
	}
}

func TestAPhotoPastTheCapIsNotRead(t *testing.T) {
	server, client, _ := withGraph(t)
	id := server.Put(jsonOf(t, fullContact()), "")
	server.SetPhoto(id, make([]byte, MaxPhotoBytes+1))
	if capped, err := client.Photo(context.Background(), id); capped != nil || err != nil {
		t.Errorf("%d bytes, %v", len(capped), err)
	}
	if err := client.SetPhoto(context.Background(), id, make([]byte, MaxPhotoBytes+1)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

func TestAStaleUpdateIsAPreconditionFailure(t *testing.T) {
	server, client, _ := withGraph(t)
	id := server.Put(jsonOf(t, fullContact()), "")
	server.Edit(id, "surname", "Elsewhere")
	if _, err := client.Update(context.Background(), id, ContactFields{Surname: "Mine"}, `W/"1"`); !errors.Is(err, ErrPreconditionFailed) {
		t.Errorf("got %v", err)
	}
}

func TestDeletingAGoneContactIsDone(t *testing.T) {
	server, client, _ := withGraph(t)
	id := server.Put(jsonOf(t, fullContact()), "")
	if err := client.Delete(context.Background(), id, `W/"1"`); err != nil {
		t.Fatal(err)
	}
	if len(server.ContactsJSON("")) != 0 {
		t.Error("still there")
	}
	if err := client.Delete(context.Background(), id, `W/"1"`); err != nil {
		t.Error(err)
	}
}

func TestAContactByIDIsNoneWhenGone(t *testing.T) {
	server, client, _ := withGraph(t)
	id := server.Put(jsonOf(t, fullContact()), "")
	if found, ok, err := client.Contact(context.Background(), id); !ok || err != nil || found.ID != id {
		t.Fatalf("%v %v %v", found, ok, err)
	}
	server.Remove(id)
	if _, ok, err := client.Contact(context.Background(), id); ok || err != nil {
		t.Errorf("%v %v", ok, err)
	}
}
