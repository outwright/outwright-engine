// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Folder is a contact folder: the default Contacts folder (Path "me") or one of its children
// ("me/contactFolders/<id>"). Its contacts are at <Path>/contacts.
type Folder struct {
	Path, Name string
}

// DefaultFolder is the default Contacts folder.
var DefaultFolder = Folder{Path: "me", Name: "Contacts"}

// Address is a Graph postal address.
type Address struct {
	Street, City, State, PostalCode, CountryOrRegion string
}

func (a Address) isEmpty() bool { return a == Address{} }

// ContactFields are the properties of a Graph contact Outwright shows and edits. Nothing else is
// ever written.
type ContactFields struct {
	GivenName, Surname, DisplayName, CompanyName, JobTitle, PersonalNotes string
	// Emails are at most three: what Graph holds.
	Emails []string
	// EmailNames is Graph's name for an address, by the address lower-cased: not shown or edited,
	// written back with the address it belongs to.
	EmailNames                 map[string]string
	MobilePhone                string
	BusinessPhones, HomePhones []string
	// Home, Business and Other are nil when Graph has none.
	Home, Business, Other *Address
}

// Contact is a contact as Graph has it: its id, ETag, its JSON as it came, and the mapped fields.
type Contact struct {
	ID, ETag string
	JSON     []byte
	Fields   ContactFields
}

// CreateMarkerID is the single-value extended property a create carries, so a create whose answer
// was lost is found instead of made twice.
const CreateMarkerID = "String {13650EE9-7D0A-4EF4-B1D7-CBC2351E215F} Name OutwrightCreateID"

// OwnProperties are the contact properties Outwright writes (and selects when reading).
var OwnProperties = map[string]bool{
	"givenName": true, "surname": true, "displayName": true, "companyName": true, "jobTitle": true,
	"personalNotes": true, "emailAddresses": true, "mobilePhone": true, "businessPhones": true, "homePhones": true,
	"homeAddress": true, "businessAddress": true, "otherAddress": true,
}

// The caps on what is read of a contact.
const (
	// maxString is one string, in characters.
	maxString = 64 * 1024
	// MaxPhotoBytes is the largest photo read; a larger one is not shown.
	MaxPhotoBytes = 512 * 1024
	maxList       = 50
	maxEmails     = 3
	pageSize      = 500
	maxID         = 1024
)

// contactSelect is the $select of a contact read.
var contactSelect = func() string {
	keys := make([]string, 0, len(OwnProperties))
	for k := range OwnProperties {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return strings.Join(append([]string{"id"}, keys...), ",")
}()

// contactPage is a listing page's contacts (entries without an id or ETag are skipped) and its
// next link.
func contactPage(data []byte) ([]Contact, bool, error) {
	root, err := rootObject(data)
	if err != nil {
		return nil, false, err
	}
	var contacts []Contact
	for _, raw := range rawEntries(root) {
		if c, ok := parseContact(raw); ok {
			contacts = append(contacts, c)
		}
	}
	link, err := linkOf(root)
	return contacts, link != nil, err
}

// FullNote is the held note in full when the app holds it cut (past the string cap): an edit that
// left the cut note alone writes this back. False when it was not cut.
func FullNote(data []byte, note string) (string, bool) {
	m, ok := objectOf(data)
	if !ok {
		return "", false
	}
	full, ok := m["personalNotes"].(string)
	if !ok || utf8.RuneCountInString(full) <= maxString || capped(full) != note {
		return "", false
	}
	return full, true
}

// FieldsOf is the fields of a contact's JSON as held (the store's server copy); false when it is
// not one.
func FieldsOf(data []byte) (ContactFields, bool) {
	c, ok := parseContact(data)
	return c.Fields, ok
}

// parseContact is one contact's JSON, false when it is not one.
func parseContact(data []byte) (Contact, bool) {
	m, ok := objectOf(data)
	if !ok {
		return Contact{}, false
	}
	id, ok1 := idString(m["id"])
	etag, ok2 := idString(m["@odata.etag"])
	if !ok1 || !ok2 {
		return Contact{}, false
	}
	return Contact{ID: id, ETag: etag, JSON: slices.Clone(data), Fields: contactFields(m)}, true
}

// idString is an id-like string: not empty and at most maxID characters.
func idString(v any) (string, bool) {
	s, ok := v.(string)
	if !ok || s == "" || utf8.RuneCountInString(s) > maxID {
		return "", false
	}
	return s, true
}

func contactFields(m map[string]any) ContactFields {
	list, _ := m["emailAddresses"].([]any)
	var emails []string
	names := map[string]string{}
	for _, e := range list[:min(len(list), maxList)] {
		entry, ok := e.(map[string]any)
		if !ok {
			continue
		}
		address, ok := entry["address"].(string)
		if !ok {
			continue
		}
		address = capped(address)
		if address != "" {
			emails = append(emails, address)
		}
		if name, ok := entry["name"].(string); ok && name != "" {
			names[strings.ToLower(address)] = capped(name)
		}
	}
	return ContactFields{
		GivenName: str(m, "givenName"), Surname: str(m, "surname"), DisplayName: str(m, "displayName"),
		CompanyName: str(m, "companyName"), JobTitle: str(m, "jobTitle"), PersonalNotes: str(m, "personalNotes"),
		Emails: emails[:min(len(emails), maxEmails)], EmailNames: names,
		MobilePhone: str(m, "mobilePhone"), BusinessPhones: strs(m, "businessPhones"), HomePhones: strs(m, "homePhones"),
		Home: address(m, "homeAddress"), Business: address(m, "businessAddress"), Other: address(m, "otherAddress"),
	}
}

// capped is s cut to maxString characters.
func capped(s string) string {
	if utf8.RuneCountInString(s) <= maxString {
		return s
	}
	n := 0
	for i := range s {
		if n == maxString {
			return s[:i]
		}
		n++
	}
	return s
}

func str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return capped(s)
}

func strs(m map[string]any, key string) []string {
	list, _ := m[key].([]any)
	var out []string
	for _, v := range list[:min(len(list), maxList)] {
		if s, ok := v.(string); ok && s != "" {
			out = append(out, capped(s))
		}
	}
	return out
}

func address(m map[string]any, key string) *Address {
	parts, ok := m[key].(map[string]any)
	if !ok {
		return nil
	}
	a := Address{Street: str(parts, "street"), City: str(parts, "city"), State: str(parts, "state"),
		PostalCode: str(parts, "postalCode"), CountryOrRegion: str(parts, "countryOrRegion")}
	if a.isEmpty() {
		return nil
	}
	return &a
}

// contactBody is the JSON of f: every own property, an absent address as all empty.
func contactBody(f ContactFields, createID string) ([]byte, error) {
	addr := func(a *Address) map[string]string {
		if a == nil {
			a = &Address{}
		}
		return map[string]string{"street": a.Street, "city": a.City, "state": a.State, "postalCode": a.PostalCode,
			"countryOrRegion": a.CountryOrRegion}
	}
	emails := []map[string]string{}
	for _, e := range f.Emails[:min(len(f.Emails), maxEmails)] {
		entry := map[string]string{"address": e}
		if name, ok := f.EmailNames[strings.ToLower(e)]; ok {
			entry["name"] = name
		}
		emails = append(emails, entry)
	}
	object := map[string]any{
		"givenName": f.GivenName, "surname": f.Surname, "displayName": f.DisplayName, "companyName": f.CompanyName,
		"jobTitle": f.JobTitle, "personalNotes": f.PersonalNotes, "emailAddresses": emails,
		"mobilePhone": f.MobilePhone, "businessPhones": orEmpty(f.BusinessPhones), "homePhones": orEmpty(f.HomePhones),
		"homeAddress": addr(f.Home), "businessAddress": addr(f.Business), "otherAddress": addr(f.Other),
	}
	if createID != "" {
		object["singleValueExtendedProperties"] = []map[string]string{{"id": CreateMarkerID, "value": createID}}
	}
	b, err := json.Marshal(object)
	if err != nil {
		return nil, fail(KindMalformed)
	}
	return b, nil
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// isSafe is whether a create id may go into a $filter literal: only a UUID's characters.
func isSafe(createID string) bool {
	if createID == "" || len(createID) > 64 {
		return false
	}
	return strings.Trim(createID, "0123456789abcdefABCDEF-") == ""
}

// markerFilter is the $filter that finds what a create with createID made.
func markerFilter(createID string) string {
	return "singleValueExtendedProperties/Any(ep: ep/id eq '" + CreateMarkerID + "' and ep/value eq '" + createID + "')"
}

// Folders is the default Contacts folder first, then its child folders.
func (c *Client) Folders(ctx context.Context) ([]Folder, error) {
	first, err := c.url("me/contactFolders", param{"$select", "id,displayName"}, param{"$top", strconv.Itoa(pageSize)})
	if err != nil {
		return nil, err
	}
	pages, err := c.pages(ctx, first, "")
	if err != nil {
		return nil, err
	}
	folders := []Folder{DefaultFolder}
	for _, page := range pages {
		root, err := rootObject(page)
		if err != nil {
			return nil, err
		}
		for _, raw := range rawEntries(root) {
			entry, ok := objectOf(raw)
			if !ok {
				continue
			}
			id, ok := idString(entry["id"])
			if !ok {
				continue
			}
			name, _ := entry["displayName"].(string)
			folders = append(folders, Folder{Path: "me/contactFolders/" + segment(id), Name: prefix(name, 256)})
		}
	}
	return folders, nil
}

// prefix is s cut to n characters.
func prefix(s string, n int) string {
	i := 0
	for at := range s {
		if i == n {
			return s[:at]
		}
		i++
	}
	return s
}

// Contacts is every contact in folder.
func (c *Client) Contacts(ctx context.Context, folder Folder) ([]Contact, error) {
	first, err := c.url(folder.Path+"/contacts", param{"$select", contactSelect}, param{"$top", strconv.Itoa(pageSize)})
	if err != nil {
		return nil, err
	}
	pages, err := c.pages(ctx, first, "")
	if err != nil {
		return nil, err
	}
	var contacts []Contact
	for _, page := range pages {
		found, _, err := contactPage(page)
		if err != nil {
			return nil, err
		}
		contacts = append(contacts, found...)
	}
	return contacts, nil
}

// Contact is the contact with id; false when Graph has none.
func (c *Client) Contact(ctx context.Context, id string) (Contact, bool, error) {
	u, err := c.url("me/contacts/"+segment(id), param{"$select", contactSelect})
	if err != nil {
		return Contact{}, false, err
	}
	data, err := c.send(ctx, http.MethodGet, u, request{})
	if errors.Is(err, ErrNotFound) {
		return Contact{}, false, nil
	}
	if err != nil {
		return Contact{}, false, err
	}
	found, ok := parseContact(data)
	if !ok {
		return Contact{}, false, fail(KindMalformed)
	}
	return found, true, nil
}

// Create makes a contact in folder, marked with createID (see Find).
func (c *Client) Create(ctx context.Context, f ContactFields, createID string, folder Folder) (Contact, error) {
	if !isSafe(createID) {
		return Contact{}, fail(KindMalformed)
	}
	body, err := contactBody(f, createID)
	if err != nil {
		return Contact{}, err
	}
	u, err := c.url(folder.Path + "/contacts")
	if err != nil {
		return Contact{}, err
	}
	data, err := c.send(ctx, http.MethodPost, u, request{body: body})
	if err != nil {
		return Contact{}, err
	}
	made, ok := parseContact(data)
	if !ok {
		return Contact{}, fail(KindMalformed)
	}
	return made, nil
}

// Find is the contact in folder a create with createID made; false when none did.
func (c *Client) Find(ctx context.Context, createID string, folder Folder) (Contact, bool, error) {
	if !isSafe(createID) {
		return Contact{}, false, fail(KindMalformed)
	}
	u, err := c.url(folder.Path+"/contacts", param{"$filter", markerFilter(createID)}, param{"$select", contactSelect})
	if err != nil {
		return Contact{}, false, err
	}
	data, err := c.send(ctx, http.MethodGet, u, request{})
	if err != nil {
		return Contact{}, false, err
	}
	found, _, err := contactPage(data)
	if err != nil || len(found) == 0 {
		return Contact{}, false, err
	}
	return found[0], true, nil
}

// Update writes f over the contact, if its ETag is still ifMatch.
func (c *Client) Update(ctx context.Context, id string, f ContactFields, ifMatch string) (Contact, error) {
	body, err := contactBody(f, "")
	if err != nil {
		return Contact{}, err
	}
	u, err := c.url("me/contacts/" + segment(id))
	if err != nil {
		return Contact{}, err
	}
	data, err := c.send(ctx, http.MethodPatch, u, request{body: body, ifMatch: ifMatch})
	if err != nil {
		return Contact{}, err
	}
	if updated, ok := parseContact(data); ok {
		return updated, nil
	}
	fresh, ok, err := c.Contact(ctx, id)
	if err != nil {
		return Contact{}, err
	}
	if !ok {
		return Contact{}, fail(KindNotFound)
	}
	return fresh, nil
}

// Photo is the contact's photo, nil when it has none or one past MaxPhotoBytes.
func (c *Client) Photo(ctx context.Context, id string) ([]byte, error) {
	u, err := c.url("me/contacts/" + segment(id) + "/photo/$value")
	if err != nil {
		return nil, err
	}
	data, err := c.send(ctx, http.MethodGet, u, request{accept: "image/*", limit: MaxPhotoBytes})
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrTooLarge) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	return data, nil
}

// SetPhoto gives the contact jpeg as its photo.
func (c *Client) SetPhoto(ctx context.Context, id string, jpeg []byte) error {
	if len(jpeg) > MaxPhotoBytes {
		return fail(KindTooLarge)
	}
	u, err := c.url("me/contacts/" + segment(id) + "/photo/$value")
	if err != nil {
		return err
	}
	if jpeg == nil {
		jpeg = []byte{}
	}
	_, err = c.send(ctx, http.MethodPut, u, request{body: jpeg, contentType: "image/jpeg"})
	return err
}

// Delete deletes the contact, if its ETag is still ifMatch ("" for any); one already gone counts
// as deleted.
func (c *Client) Delete(ctx context.Context, id, ifMatch string) error {
	u, err := c.url("me/contacts/" + segment(id))
	if err != nil {
		return err
	}
	_, err = c.send(ctx, http.MethodDelete, u, request{ifMatch: ifMatch})
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
