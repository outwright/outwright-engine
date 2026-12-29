// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"context"
	"fmt"
	"strconv"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// Bounds on a search.
const (
	defaultLimit = 20
	maxLimit     = 100
)

// Read is the read commands: contacts.search, contacts.get, contacts.books and contacts.conflicts.
func Read(d Deps) []commands.Spec {
	limits := d.limits()
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "contacts.search", CLIPath: "contacts", CLICommon: true, Title: "Search contacts", Group: group,
				Summary: "Find contacts by name, company, address or phone number. With no words, every contact.",
				Class:   protocol.ClassRead, Read: true,
				Params: []protocol.Param{
					{Name: "query", Kind: protocol.KindString, Positional: 1, Help: "What to look for: Anna, example.org, 070"},
					{Name: "book", Kind: protocol.KindID, Of: protocol.OfBook, Help: "Only this address book's contacts, by name: Contacts"},
					{Name: "account", Kind: protocol.KindID, Of: protocol.OfAccount, Help: "Only this account's contacts: you@example.org"},
					{Name: "limit", Kind: protocol.KindInt, Default: strconv.Itoa(limits.SearchDefault), Help: "At most this many contacts"},
				},
				Trusted: contactTrusted,
			},
			Run: d.search,
		},
		{
			Command: protocol.Command{
				Name: "contacts.get", CLIPath: "contacts show", Title: "Read a contact", Group: group,
				Summary: "Show a contact: names, addresses, phone numbers and note.",
				Class:   protocol.ClassRead, Read: true,
				Params:  []protocol.Param{idParam},
				Trusted: contactTrusted,
			},
			Run: d.get,
		},
		{
			Command: protocol.Command{
				Name: "contacts.books", CLIPath: "contacts books", Title: "List address books", Group: group,
				Summary: "Show your accounts' address books.",
				Class:   protocol.ClassRead, Read: true,
				Trusted: []string{"id", "account", "name", "read_only", "via"},
			},
			Run: d.books,
		},
		conflictRead(d),
	}
}

// searchCursor is where a search's next page starts, with the search itself: a cursor is sent back
// alone.
type searchCursor struct {
	Query   string `json:"q,omitempty"`
	Book    string `json:"b,omitempty"`
	Account string `json:"a,omitempty"`
	Limit   int    `json:"n"`
	Offset  int    `json:"o"`
}

const searchCursorPrefix = "c1."

func (c searchCursor) String() string { return commands.EncodeCursor(searchCursorPrefix, c) }

// errOtherSearch is a cursor no search gave, or one sent with another search's words.
var errOtherSearch = commands.Fail(protocol.CodeResolveFailed, "the page asked for is not one this search gave; search again")

func readSearchCursor(s string) (searchCursor, error) {
	var c searchCursor
	if !commands.DecodeCursor(searchCursorPrefix, s, &c) || c.Offset <= 0 {
		return searchCursor{}, errOtherSearch
	}
	return c, nil
}

func (d Deps) search(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	cur := searchCursor{Query: req.Params["query"], Book: req.Params["book"], Account: req.Params["account"]}
	cur.Limit, _ = strconv.Atoi(req.Params["limit"])
	if req.Cursor != "" {
		var err error
		if cur, err = readSearchCursor(req.Cursor); err != nil {
			return commands.Result{}, err
		}
		for _, p := range []struct{ name, held string }{{"query", cur.Query}, {"book", cur.Book}, {"account", cur.Account}} {
			if v := req.Params[p.name]; v != "" && v != p.held {
				return commands.Result{}, errOtherSearch
			}
		}
	}
	cur.Limit = max(1, min(cur.Limit, d.limits().SearchMax))
	books, err := d.searchedBooks(ctx, cur.Book, cur.Account)
	if err != nil {
		return commands.Result{}, err
	}
	// One more than the page, to know whether more remain.
	found, err := d.DAV.SearchContacts(ctx, cur.Query, books, cur.Offset, cur.Limit+1)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	res := commands.Result{}
	if len(found) > cur.Limit {
		found = found[:cur.Limit]
		cur.Offset += cur.Limit
		res.Next = cur.String()
	}
	answer := SearchAnswer{Contacts: make([]Contact, 0, len(found))}
	for _, c := range found {
		answer.Contacts = append(answer.Contacts, row(c, false))
	}
	res.Payload, res.Answer = answer, count(len(answer.Contacts), "contact")
	if res.Next != "" {
		res.Answer += " More remain."
	}
	return res, nil
}

// searchedBooks is the address books a search is limited to: the book named, the account's books,
// both (the book when it is the account's), or nil for every book.
func (d Deps) searchedBooks(ctx context.Context, book, account string) ([]model.AddressBookID, error) {
	var want model.AddressBookID
	if book != "" {
		id, err := model.ParseAddressBookID(book)
		if err != nil {
			return nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: fmt.Sprintf("%q is not an address book's id.", book), Param: "book"}
		}
		want = id
	}
	if account == "" {
		if want == 0 {
			return nil, nil
		}
		return []model.AddressBookID{want}, nil
	}
	all, err := d.DAV.AddressBooks(ctx)
	if err != nil {
		return nil, failure(err)
	}
	books := []model.AddressBookID{}
	for _, b := range all {
		if string(b.AccountID) == account && (want == 0 || b.ID == want) {
			books = append(books, b.ID)
		}
	}
	return books, nil
}

func (d Deps) get(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := contactID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	c, err := d.DAV.Contact(ctx, id)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: ContactAnswer{Contact: row(c, true)}}, nil
}

func (d Deps) books(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
	all, err := d.DAV.AddressBooks(ctx)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	answer := BooksAnswer{Books: make([]Book, 0, len(all))}
	via := map[model.AccountID]string{}
	for _, b := range all {
		if _, known := via[b.AccountID]; !known {
			v, _ := d.DAV.ContactsVia(ctx, b.AccountID)
			via[b.AccountID] = string(v)
		}
		answer.Books = append(answer.Books, Book{ID: b.ID.Wire(), Account: string(b.AccountID), Name: b.Name, ReadOnly: b.IsReadOnly,
			Via: via[b.AccountID]})
	}
	return commands.Result{Payload: answer, Answer: count(len(answer.Books), "address book")}, nil
}
