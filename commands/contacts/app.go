// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	contactsvc "github.com/outwright/outwright-engine/services/contacts"
	"github.com/outwright/outwright-engine/services/davsync"
)

// The app's own contact commands beside those every client has: the Contacts tab's list, a
// contact's photo, the editor's save (labels, postal addresses and the photo too), the ways on from
// a change the server did not take, and the changes not yet sent.

// Bounds on the list.
const (
	defaultListed = 200
	maxListedPage = 500
	// maxEntriesText is the longest list of entries contacts.save reads.
	maxEntriesText = 256 << 10
)

// PhotoAnswer is contacts.photo's answer: the photo in base64, none for a contact without one. A
// photo is at most contactsvc.MaxPhotoBytes, within one piece of an answer (protocol.TransferChunk).
type PhotoAnswer struct {
	ID   string `json:"id"`
	Data string `json:"data,omitempty"`
}

// CountAnswer is contacts.pending's answer.
type CountAnswer struct {
	Count int `json:"count"`
}

// IDAnswer is the answer of a change that names its contact only.
type IDAnswer struct {
	ID string `json:"id"`
}

var entryFields = []protocol.Param{
	{Name: "label", Kind: protocol.KindString}, {Name: "value", Kind: protocol.KindString, Required: true},
	{Name: "origin", Kind: protocol.KindString},
}

var placeFields = []protocol.Param{
	{Name: "label", Kind: protocol.KindString}, {Name: "street", Kind: protocol.KindString},
	{Name: "locality", Kind: protocol.KindString}, {Name: "region", Kind: protocol.KindString},
	{Name: "postal_code", Kind: protocol.KindString}, {Name: "country", Kind: protocol.KindString},
	{Name: "origin", Kind: protocol.KindString},
}

// App is the app's contact commands: contacts.list, contacts.photo and contacts.pending (read),
// contacts.save, contacts.discard_failed and contacts.retry_photo (change).
func App(d Deps) []commands.Spec {
	saveParams := []protocol.Param{{Name: "id", Kind: protocol.KindID}, {Name: "book", Kind: protocol.KindID, Of: protocol.OfBook,
		Help: "A new contact's address book, as overview names it; left out: the first one that can be changed"},
		{Name: "version", Kind: protocol.KindString}}
	for _, p := range detailParams() {
		if p.Name != "emails" && p.Name != "phones" {
			saveParams = append(saveParams, p)
		}
	}
	saveParams = append(saveParams,
		protocol.Param{Name: "emails", Kind: protocol.KindObjects, Fields: entryFields},
		protocol.Param{Name: "phones", Kind: protocol.KindObjects, Fields: entryFields},
		protocol.Param{Name: "addresses", Kind: protocol.KindObjects, Fields: placeFields},
		protocol.Param{Name: "photo", Kind: protocol.KindData},
		protocol.Param{Name: "remove_photo", Kind: protocol.KindBool, Default: protocol.BoolNo})
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "contacts.list", Title: "List contacts", Group: group,
				Summary: "List the contacts of the address books chosen whose name, organisation or address holds the text, or those holding an address.",
				Class:   protocol.ClassRead, Read: true,
				Params: []protocol.Param{{Name: "books", Kind: protocol.KindIDs, Of: protocol.OfBook}, {Name: "query", Kind: protocol.KindString},
					{Name: "email", Kind: protocol.KindString},
					{Name: "limit", Kind: protocol.KindInt, Default: strconv.Itoa(d.limits().ListDefault)}},
				Trusted: contactTrusted,
			},
			Run: d.list,
		},
		{
			Command: protocol.Command{
				Name: "contacts.photo", Title: "Read a contact's photo", Group: group,
				Summary: "Read a contact's photo; with fetch, a server keeping photos apart is asked for it first.",
				Class:   protocol.ClassRead, Read: true,
				Params:  []protocol.Param{idParam, {Name: "fetch", Kind: protocol.KindBool, Default: protocol.BoolNo}},
				Trusted: []string{"id", "data"}, // the photo is base64 bytes, decoded on purpose
			},
			Run: d.photo,
		},
		{
			Command: protocol.Command{
				Name: "contacts.pending", Title: "Count unsent contact changes", Group: group,
				Summary: "How many of the account's contact changes are not on the server yet.",
				Class:   protocol.ClassRead, Read: true,
				Params:  []protocol.Param{{Name: "account", Kind: protocol.KindID, Required: true, Of: protocol.OfAccount}},
				Trusted: []string{"count"},
			},
			Run: d.pending,
		},
		{
			Command: protocol.Command{
				Name: "contacts.save", Title: "Save a contact from the editor", Group: group,
				Summary: "Store what the contact editor saves: a new contact, or what was changed of one, with labels, postal addresses and its photo.",
				Class:   protocol.ClassChange,
				Params:  saveParams,
				Trusted: contactTrusted,
			},
			Run:      d.save,
			Accounts: d.saveAccount,
		},
		{
			Command: protocol.Command{
				Name: "contacts.discard_failed", Title: "Give up a refused contact change", Group: group,
				Summary: "Give up your change of a contact the server refused: the server's version comes back.",
				Class:   protocol.ClassDelete, Destructive: true,
				Params:  []protocol.Param{idParam},
				Trusted: []string{"id"},
			},
			Run:      d.discardFailed,
			Accounts: d.contactAccount,
		},
		{
			Command: protocol.Command{
				Name: "contacts.retry_photo", Title: "Send a refused photo again", Group: group,
				Summary: "Send a contact's photo the server did not take once more.",
				Class:   protocol.ClassChange,
				Params:  []protocol.Param{idParam},
				Trusted: []string{"id"},
			},
			Run:      d.retryPhoto,
			Accounts: d.contactAccount,
		},
	}
}

// listCursor is where the next page of contacts.list starts, with what it lists.
type listCursor struct {
	Books  []int64 `json:"b,omitempty"`
	Query  string  `json:"q,omitempty"`
	Email  string  `json:"e,omitempty"`
	Limit  int     `json:"n"`
	Offset int     `json:"o,omitempty"`
	// Key and ID are the place the list goes on from (store.ContactAt); Offset the contacts
	// holding an address go on from.
	Key string `json:"k,omitempty"`
	ID  int64  `json:"i,omitempty"`
}

const listCursorPrefix = "v1."

func (c listCursor) String() string { return commands.EncodeCursor(listCursorPrefix, c) }

// readListCursor is a cursor contacts.list gave; any other text does not resolve.
func readListCursor(s string) (listCursor, error) {
	var c listCursor
	if !commands.DecodeCursor(listCursorPrefix, s, &c) || c.Offset <= 0 && c.ID <= 0 || c.Offset < 0 || len(c.Key) > maxField ||
		len(c.Books) > maxListedPage || len(c.Query) > maxField || len(c.Email) > maxValue {
		return listCursor{}, commands.Fail(protocol.CodeResolveFailed, "That page of contacts is not one this list gave.")
	}
	return c, nil
}

func (d Deps) list(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	var cur listCursor
	if req.Cursor != "" {
		var err error
		if cur, err = readListCursor(req.Cursor); err != nil {
			return commands.Result{}, err
		}
	} else {
		cur.Limit, _ = strconv.Atoi(req.Params["limit"])
		cur.Query, cur.Email = req.Params["query"], strings.TrimSpace(req.Params["email"])
		if len(cur.Query) > maxField || len(cur.Email) > maxValue {
			return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "That is too long.")
		}
		if text := req.Params["books"]; text != "" {
			for part := range strings.SplitSeq(text, ",") {
				if part = strings.TrimSpace(part); part == "" {
					continue
				}
				id, err := model.ParseAddressBookID(part)
				if err != nil {
					return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: fmt.Sprintf("%q is not an address book's id.", part),
						Param: "books"}
				}
				cur.Books = append(cur.Books, int64(id))
			}
			if len(cur.Books) > d.limits().ListMax {
				return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: fmt.Sprintf("Give at most %d address books.", d.limits().ListMax),
					Param: "books"}
			}
			// Books named, none of them real, list nothing rather than everything.
			if len(cur.Books) == 0 {
				cur.Books = []int64{0}
			}
		}
	}
	cur.Limit = max(1, min(cur.Limit, d.limits().ListMax))
	var page []model.Contact
	res := commands.Result{}
	if cur.Email != "" {
		all, err := d.DAV.ContactsWithEmail(ctx, cur.Email)
		if err != nil {
			return commands.Result{}, failure(err)
		}
		if cur.Books != nil {
			all = keepBooks(all, cur.Books)
		}
		page = all[min(cur.Offset, len(all)):]
		if len(page) > cur.Limit {
			page = page[:cur.Limit]
			cur.Offset += cur.Limit
			res.Next = cur.String()
		}
	} else {
		var books []model.AddressBookID
		if cur.Books != nil {
			books = make([]model.AddressBookID, 0, len(cur.Books))
			for _, b := range cur.Books {
				books = append(books, model.AddressBookID(b))
			}
		}
		// One read, which the store bounds: text few contacts hold answers what that read found,
		// fewer than a page, with a cursor to read on from where it ended.
		at := davsync.ContactPlace{Key: cur.Key, ID: model.ContactID(cur.ID)}
		found, at, more, err := d.DAV.ListContactsAfter(ctx, books, cur.Query, at, cur.Limit)
		if err != nil {
			return commands.Result{}, failure(err)
		}
		page = found
		// A full page: whether any follows, so the last page carries no next (one bounded read).
		if more && len(page) == cur.Limit {
			after, _, rest, err := d.DAV.ListContactsAfter(ctx, books, cur.Query, at, 1)
			if err != nil {
				return commands.Result{}, failure(err)
			}
			more = len(after) > 0 || rest
		}
		if next := at; more {
			cur.Key, cur.ID = next.Key, int64(next.ID)
			res.Next = cur.String()
		}
	}
	answer := SearchAnswer{Contacts: make([]Contact, 0, len(page))}
	for _, c := range page {
		answer.Contacts = append(answer.Contacts, row(c, false))
	}
	res.Payload, res.Answer = answer, count(len(answer.Contacts), "contact")
	if res.Next != "" {
		res.Answer += " More remain."
	}
	return res, nil
}

func keepBooks(all []model.Contact, books []int64) []model.Contact {
	out := all[:0:0]
	for _, c := range all {
		for _, b := range books {
			if int64(c.AddressBookID) == b {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

func (d Deps) photo(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := contactID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	data, err := d.DAV.ContactPhoto(ctx, id, req.Params["fetch"] == protocol.BoolYes)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	if len(data) == 0 {
		return commands.Result{Payload: PhotoAnswer{ID: id.Wire()}, Answer: "No photo."}, nil
	}
	return commands.Result{Payload: PhotoAnswer{ID: id.Wire(), Data: base64.StdEncoding.EncodeToString(data)},
		Answer: "A photo of " + strconv.Itoa(max(1, (len(data)+512)/1024)) + " KB."}, nil
}

func (d Deps) pending(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	account := model.AccountID(req.Params["account"])
	if _, err := d.DAV.AccountAddress(ctx, account); err != nil {
		return commands.Result{}, failure(err)
	}
	n, err := d.DAV.UnsentChanges(ctx, account, false)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: CountAnswer{Count: n}, Answer: count(n, "change") + " not on the server yet."}, nil
}

// entryWire is an entry of contacts.save's lists, every value a string as protocol.KindObjects has it.
type entryWire struct {
	Label      string `json:"label"`
	Value      string `json:"value"`
	Street     string `json:"street"`
	Locality   string `json:"locality"`
	Region     string `json:"region"`
	PostalCode string `json:"postal_code"`
	Country    string `json:"country"`
	Origin     string `json:"origin"`
}

// readEntries is a list of contacts.save: at most maxListed entries, each trimmed and bounded, the
// empty left out; origin a place in the server's card, or none.
func readEntries(text, name string) ([]entryWire, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	if len(text) > maxEntriesText {
		return nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "That list is too long.", Param: name}
	}
	var list []entryWire
	if err := json.Unmarshal([]byte(text), &list); err != nil {
		return nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "That is not a list of entries.", Param: name}
	}
	if len(list) > maxListed {
		return nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: fmt.Sprintf("Give at most %d entries.", maxListed), Param: name}
	}
	out := make([]entryWire, 0, len(list))
	for _, e := range list {
		for _, f := range []*string{&e.Label, &e.Value, &e.Street, &e.Locality, &e.Region, &e.PostalCode, &e.Country} {
			*f = strings.TrimSpace(*f)
			if len(*f) > maxField {
				return nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "One of the entries is too long.", Param: name}
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// origin is an entry's place in the server's card; nil for none, or for text that is no place.
func (e entryWire) origin() *int {
	n, err := strconv.Atoi(e.Origin)
	if err != nil || n < 0 || n >= maxListed {
		return nil
	}
	return &n
}

// labeledOf is the addresses or numbers of a list: those with no value left out, a value over
// maxValue refused.
func labeledOf(list []entryWire, name string, origins bool) ([]model.Labeled, error) {
	out := make([]model.Labeled, 0, len(list))
	for _, e := range list {
		if e.Value == "" {
			continue
		}
		if len(e.Value) > maxValue {
			return nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "One of the entries is too long.", Param: name}
		}
		l := model.Labeled{Label: e.Label, Value: e.Value}
		if origins {
			l.Origin = e.origin()
		}
		out = append(out, l)
	}
	return out, nil
}

// placesOf is the postal addresses of a list: the blank ones left out.
func placesOf(list []entryWire, origins bool) []model.PostalAddress {
	out := make([]model.PostalAddress, 0, len(list))
	for _, e := range list {
		if e.Street == "" && e.Locality == "" && e.Region == "" && e.PostalCode == "" && e.Country == "" {
			continue
		}
		p := model.PostalAddress{Label: e.Label, Street: e.Street, Locality: e.Locality, Region: e.Region,
			PostalCode: e.PostalCode, Country: e.Country}
		if origins {
			p.Origin = e.origin()
		}
		out = append(out, p)
	}
	return out
}

// applySaved sets what a save gives: the texts, and each list given in place of the list. Where
// an entry was read from is kept only when origins (the details are those the editor opened).
func applySaved(dst *model.ContactDetails, params map[string]string, origins bool) error {
	if err := applyTexts(dst, params); err != nil {
		return err
	}
	for _, f := range []struct {
		name string
		to   *[]model.Labeled
	}{{"emails", &dst.Emails}, {"phones", &dst.Phones}} {
		text, given := params[f.name]
		if !given {
			continue
		}
		list, err := readEntries(text, f.name)
		if err != nil {
			return err
		}
		if *f.to, err = labeledOf(list, f.name, origins); err != nil {
			return err
		}
	}
	if text, given := params["addresses"]; given {
		list, err := readEntries(text, "addresses")
		if err != nil {
			return err
		}
		dst.Addresses = placesOf(list, origins)
	}
	return nil
}

// savedPhoto is the photo a save gives: nil and false for none given.
func savedPhoto(params map[string]string) ([]byte, bool, error) {
	text, given := params["photo"]
	if !given || text == "" {
		return nil, false, nil
	}
	if len(text) > base64.StdEncoding.EncodedLen(contactsvc.MaxPhotoBytes) {
		return nil, false, &commands.Failure{Code: protocol.CodeTooLarge,
			Msg: fmt.Sprintf("A photo is at most %d KB.", contactsvc.MaxPhotoBytes/1024), Param: "photo"}
	}
	data, err := base64.StdEncoding.DecodeString(text)
	if err != nil || contactsvc.SafePhoto(data) == nil {
		return nil, false, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "The photo is not a picture a contact can have.", Param: "photo"}
	}
	return data, true, nil
}

func (d Deps) save(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	photo, hasPhoto, err := savedPhoto(req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	removes := req.Params["remove_photo"] == protocol.BoolYes
	if req.Params["id"] == "" {
		book, err := d.targetBook(ctx, req.Params["book"])
		if err != nil {
			return commands.Result{}, err
		}
		var details model.ContactDetails
		if err := applySaved(&details, req.Params, false); err != nil {
			return commands.Result{}, err
		}
		if details.Name() == "" {
			return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "a contact needs a name, an organisation or an address")
		}
		id, err := d.DAV.CreateContactWithPhoto(ctx, details, photo, book.ID)
		if err != nil {
			return commands.Result{}, failure(err)
		}
		d.changed(book.AccountID)
		return d.answerContact(ctx, id, "Made.")
	}
	id, err := contactID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	c, err := d.DAV.Contact(ctx, id)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	// Opened from details sync has changed since: where its entries were read from means nothing
	// in the card now.
	opened := req.Params["version"]
	details := c.Details
	if err := applySaved(&details, req.Params, opened == "" || opened == version(c.Details)); err != nil {
		return commands.Result{}, err
	}
	if details.Name() == "" {
		return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "a contact needs a name, an organisation or an address")
	}
	switch {
	case hasPhoto:
		err = d.DAV.UpdateContactAndPhoto(ctx, id, details, photo)
	case removes:
		err = d.DAV.UpdateContactAndPhoto(ctx, id, details, nil)
	default:
		err = d.DAV.UpdateContact(ctx, id, details)
	}
	if err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(c.AccountID)
	return d.answerContact(ctx, id, "Saved.")
}

// saveAccount is the account a save changes: its contact's, else its book's.
func (d Deps) saveAccount(ctx context.Context, req commands.Request) ([]model.AccountID, error) {
	if req.Params["id"] != "" {
		return d.contactAccount(ctx, req)
	}
	return d.bookAccount(ctx, req)
}

func (d Deps) discardFailed(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := contactID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	c, err := d.DAV.Contact(ctx, id)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	if err := d.DAV.DiscardFailedContactChange(ctx, id); err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(c.AccountID)
	return commands.Result{Payload: IDAnswer{ID: id.Wire()}, Answer: "The server's version is back."}, nil
}

func (d Deps) retryPhoto(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := contactID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	c, err := d.DAV.Contact(ctx, id)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	if err := d.DAV.RetryFailedContactPhoto(ctx, id); err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(c.AccountID)
	return commands.Result{Payload: IDAnswer{ID: id.Wire()}, Answer: "The photo is sent again."}, nil
}
