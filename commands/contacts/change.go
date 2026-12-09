// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/davsync"
)

// Bounds on what a change takes.
const (
	maxField = 1_000
	maxNote  = 64 << 10
	// maxValue is the longest address or number.
	maxValue = 320
	// confirmTime bounds looking up the name a question names.
	confirmTime = 5 * time.Second
)

func detailParams() []protocol.Param {
	return []protocol.Param{
		{Name: "given_name", Kind: protocol.KindString, CLIName: "first-name", Help: "First name: Anna"},
		{Name: "family_name", Kind: protocol.KindString, CLIName: "last-name", Help: "Last name: Berg"},
		{Name: "display_name", Kind: protocol.KindString, CLIName: "name", Help: "The name shown for the contact: Anna Berg"},
		{Name: "organization", Kind: protocol.KindString, CLIName: "company", Help: "Company or organisation: Example AB"},
		{Name: "title", Kind: protocol.KindString, CLIName: "job-title", Help: "Job title: Engineer"},
		{Name: "note", Kind: protocol.KindString, Help: "A note on the contact"},
		{Name: "emails", Kind: protocol.KindString, CLIName: "email", Repeat: true, Help: "An email address: anna@example.org"},
		{Name: "phones", Kind: protocol.KindString, CLIName: "phone", Repeat: true, Help: "A phone number: +46 70 123 45 67"},
	}
}

// changeParams are a change's details, with an address or number added or removed one at a time.
func changeParams() []protocol.Param {
	details := detailParams()
	for i := range details {
		switch details[i].Name {
		case "emails":
			details[i].Help = "An email address: anna@example.org; the ones given replace those the contact had"
		case "phones":
			details[i].Help = "A phone number: +46 70 123 45 67; the ones given replace those the contact had"
		}
	}
	return append(details,
		protocol.Param{Name: "add_emails", Kind: protocol.KindString, CLIName: "add-email", Repeat: true,
			Help: "Add an email address: anna@example.org; the others stay"},
		protocol.Param{Name: "remove_emails", Kind: protocol.KindString, CLIName: "remove-email", Repeat: true,
			Help: "Remove an email address: anna@example.org; the others stay"},
		protocol.Param{Name: "add_phones", Kind: protocol.KindString, CLIName: "add-phone", Repeat: true,
			Help: "Add a phone number: +46 70 123 45 67; the others stay"},
		protocol.Param{Name: "remove_phones", Kind: protocol.KindString, CLIName: "remove-phone", Repeat: true,
			Help: "Remove a phone number: +46 70 123 45 67; the others stay"})
}

// newDetails are a new contact's details, its name the words without an option.
func newDetails() []protocol.Param {
	out := detailParams()
	out[2].Positional = 1
	return out
}

// noName is the refusal of a contact with nothing to call it by.
func noName() error {
	return &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "A contact needs a name, a company or an address."}
}

// idParam is the contact a command names.
var idParam = protocol.Param{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1, Of: protocol.OfContact,
	Help: "The contact: its name, an address, or its id as the list of contacts shows it"}

// Change is the commands that change the contacts: contacts.create, contacts.update and
// contacts.resolve (change), and contacts.delete (delete). Each is made here at once and reaches the server through the
// account's queue.
func Change(d Deps) []commands.Spec {
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "contacts.create", CLIPath: "contacts add", CLICommon: true, Title: "Make a contact", Group: group,
				Summary: "Add a contact. It needs a name, a company or an address.",
				Class:   protocol.ClassChange,
				Params: append([]protocol.Param{{Name: "book", Kind: protocol.KindID, Of: protocol.OfBook,
					Help: "The address book it goes in, by name: Contacts; your first one you can change when left out"}}, newDetails()...),
				Trusted: contactTrusted,
			},
			Run:      d.create,
			Accounts: d.bookAccount,
		},
		{
			Command: protocol.Command{
				Name: "contacts.update", CLIPath: "contacts edit", Title: "Change a contact", Group: group,
				Summary: "Change a contact. What you give changes, the rest stays; addresses or numbers given replace the old ones, or are added or removed one at a time.",
				Class:   protocol.ClassChange,
				Params:  append([]protocol.Param{idParam}, changeParams()...),
				Trusted: contactTrusted,
			},
			Run:      d.update,
			Accounts: d.contactAccount,
		},
		{
			Command: protocol.Command{
				Name: "contacts.delete", CLIPath: "contacts delete", Title: "Delete a contact", Group: group,
				Summary: "Delete a contact.",
				Class:   protocol.ClassDelete,
				Params:  []protocol.Param{idParam},
				Trusted: []string{"id"},
			},
			Run:      d.delete,
			Confirm:  d.confirmDelete,
			Accounts: d.contactAccount,
		},
		conflictChange(d),
	}
}

// apply sets the details the params give: a text trimmed, a list replacing the list (an address
// or number already there keeping its label).
func apply(dst *model.ContactDetails, params map[string]string) error {
	if err := applyTexts(dst, params); err != nil {
		return err
	}
	return applyLists(dst, params)
}

// applyTexts sets the names, organisation, title and note the params give, trimmed.
func applyTexts(dst *model.ContactDetails, params map[string]string) error {
	for _, f := range []struct {
		name string
		to   *string
		max  int
	}{{"given_name", &dst.GivenName, maxField}, {"family_name", &dst.FamilyName, maxField}, {"display_name", &dst.DisplayName, maxField},
		{"organization", &dst.Organization, maxField}, {"title", &dst.Title, maxField}, {"note", &dst.Note, maxNote}} {
		v, given := params[f.name]
		if !given {
			continue
		}
		if len(v) > f.max {
			return &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "That is too long.", Param: f.name}
		}
		*f.to = strings.TrimSpace(v)
	}
	return nil
}

// applyLists sets the addresses and numbers the params give, each list split at commas and
// semicolons replacing the list (an address or number already there keeping its label).
func applyLists(dst *model.ContactDetails, params map[string]string) error {
	for _, f := range []struct {
		name string
		to   *[]model.Labeled
		same func(a, b string) bool
		what string
	}{{"emails", &dst.Emails, strings.EqualFold, "addresses"}, {"phones", &dst.Phones, func(a, b string) bool { return a == b }, "numbers"}} {
		v, given := params[f.name]
		if !given {
			continue
		}
		list, err := listed(v, f.name, f.what)
		if err != nil {
			return err
		}
		next := make([]model.Labeled, 0, len(list))
		for _, value := range list {
			item := model.Labeled{Value: value}
			for _, held := range *f.to {
				if f.same(held.Value, value) {
					item = held
					break
				}
			}
			next = append(next, item)
		}
		*f.to = next
	}
	return nil
}

// applyOneByOne adds and removes the addresses and numbers the params give, the others kept; an
// address or number to remove that is not there is no fault. Neither goes with the whole list.
func applyOneByOne(dst *model.ContactDetails, params map[string]string) error {
	for _, f := range []struct {
		list, add, remove string
		to                *[]model.Labeled
		same              func(a, b string) bool
		what              string
	}{{"emails", "add_emails", "remove_emails", &dst.Emails, strings.EqualFold, "addresses"},
		{"phones", "add_phones", "remove_phones", &dst.Phones, samePhone, "numbers"}} {
		_, whole := params[f.list]
		for _, name := range []string{f.remove, f.add} {
			v, given := params[name]
			if !given {
				continue
			}
			if whole {
				return &commands.Failure{Code: protocol.CodeResolveFailed, Param: name,
					Msg: fmt.Sprintf("Give the %s to replace them all, or those to add or remove, not both.", f.what)}
			}
			values, err := listed(v, name, f.what)
			if err != nil {
				return err
			}
			for _, value := range values {
				held := slices.ContainsFunc(*f.to, func(l model.Labeled) bool { return f.same(l.Value, value) })
				switch {
				case name == f.remove:
					*f.to = slices.DeleteFunc(slices.Clone(*f.to), func(l model.Labeled) bool { return f.same(l.Value, value) })
				case !held:
					*f.to = append(slices.Clone(*f.to), model.Labeled{Value: value})
				}
			}
		}
		if len(*f.to) > maxListed {
			return &commands.Failure{Code: protocol.CodeResolveFailed, Msg: fmt.Sprintf("A contact holds at most %d %s.", maxListed, f.what), Param: f.add}
		}
	}
	return nil
}

// samePhone is whether two numbers are one: the same digits, or the same text when neither has any.
func samePhone(a, b string) bool {
	digits := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, s)
	}
	if da, db := digits(a), digits(b); da != "" || db != "" {
		return da == db
	}
	return strings.TrimSpace(a) == strings.TrimSpace(b)
}

// splitName is a name given alone as first and last name: the last word the last name, the words
// before it the first name; one word is a first name.
func splitName(name string) (given, family string) {
	words := strings.Fields(name)
	switch len(words) {
	case 0:
		return "", ""
	case 1:
		return words[0], ""
	}
	return strings.Join(words[:len(words)-1], " "), words[len(words)-1]
}

// personName is the first and last name as one name.
func personName(d model.ContactDetails) string {
	var parts []string
	for _, p := range []string{d.GivenName, d.FamilyName} {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, " ")
}

// listed is a list param's values: split at commas and semicolons, trimmed, the empty left out;
// what is what they are, for a person.
func listed(text, name, what string) ([]string, error) {
	var out []string
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ';' }) {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		if len(part) > maxValue {
			return nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: fmt.Sprintf("One of the %s is too long.", what), Param: name}
		}
		out = append(out, part)
	}
	if len(out) > maxListed {
		return nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: fmt.Sprintf("Give at most %d %s.", maxListed, what), Param: name}
	}
	return out, nil
}

func (d Deps) create(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	book, err := d.targetBook(ctx, req.Params["book"])
	if err != nil {
		return commands.Result{}, err
	}
	var details model.ContactDetails
	if err := apply(&details, req.Params); err != nil {
		return commands.Result{}, err
	}
	if details.GivenName == "" && details.FamilyName == "" {
		details.GivenName, details.FamilyName = splitName(details.DisplayName)
	}
	if details.Name() == "" {
		return commands.Result{}, noName()
	}
	id, err := d.DAV.CreateContact(ctx, details, book.ID)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(book.AccountID)
	return d.answerContact(ctx, id, "Added "+details.Name()+".")
}

// targetBook is the address book a create names, else the first writable one.
func (d Deps) targetBook(ctx context.Context, text string) (model.AddressBook, error) {
	var want model.AddressBookID
	if text != "" {
		id, err := model.ParseAddressBookID(text)
		if err != nil {
			return model.AddressBook{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: fmt.Sprintf("%q is not an address book's id.", text), Param: "book"}
		}
		want = id
	}
	all, err := d.DAV.AddressBooks(ctx)
	if err != nil {
		return model.AddressBook{}, failure(err)
	}
	for _, b := range all {
		switch {
		case want != 0 && b.ID == want && b.IsReadOnly:
			return model.AddressBook{}, &commands.Failure{Code: CodeNotEditable, Msg: "That address book is read-only.", Param: "book"}
		case want != 0 && b.ID == want, want == 0 && !b.IsReadOnly:
			return b, nil
		}
	}
	if want != 0 {
		return model.AddressBook{}, &commands.Failure{Code: protocol.CodeNotFound, Msg: "There is no such address book.", Param: "book"}
	}
	return model.AddressBook{}, commands.Fail(CodeNoContacts, "None of your accounts has an address book a contact can go in.")
}

func (d Deps) answerContact(ctx context.Context, id model.ContactID, text string) (commands.Result, error) {
	c, err := d.DAV.Contact(ctx, id)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: ContactAnswer{Contact: row(c, true)}, Answer: text}, nil
}

func (d Deps) update(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := contactID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	c, err := d.DAV.Contact(ctx, id)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	details := c.Details
	if err := apply(&details, req.Params); err != nil {
		return commands.Result{}, err
	}
	if err := applyOneByOne(&details, req.Params); err != nil {
		return commands.Result{}, err
	}
	_, shown := req.Params["display_name"]
	_, given := req.Params["given_name"]
	_, family := req.Params["family_name"]
	if (given || family) && !shown && strings.EqualFold(strings.TrimSpace(c.Details.DisplayName), personName(c.Details)) {
		// The name shown was made from the names, so it follows them.
		details.DisplayName = personName(details)
	}
	if details.Name() == "" {
		return commands.Result{}, noName()
	}
	if err := d.DAV.UpdateContact(ctx, id, details); err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(c.AccountID)
	return d.answerContact(ctx, id, "Changed the contact.")
}

func (d Deps) delete(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := contactID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	c, err := d.DAV.Contact(ctx, id)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	if err := d.DAV.DeleteContact(ctx, id); err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(c.AccountID)
	return commands.Result{Payload: DeleteAnswer{ID: id.Wire()}, Answer: "Deleted the contact."}, nil
}

// confirmDelete is the question a delete asks the owner, naming the contact.
func (d Deps) confirmDelete(req commands.Request) protocol.Ask {
	id, err := model.ParseContactID(req.Params["id"])
	if err != nil {
		return protocol.Ask{Text: "Delete a contact?"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
	defer cancel()
	c, err := d.DAV.Contact(ctx, id)
	if err != nil {
		return protocol.Ask{Text: "Delete a contact?"}
	}
	return protocol.Ask{Text: "Delete the contact " + strconv.Quote(c.Details.Name()) + "?"}
}

// contactAccount is the account the contact a command names belongs to; none for one not held.
func (d Deps) contactAccount(ctx context.Context, req commands.Request) ([]model.AccountID, error) {
	id, err := contactID(req.Params["id"])
	if err != nil {
		return nil, err
	}
	c, err := d.DAV.Contact(ctx, id)
	switch {
	case errors.Is(err, davsync.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	}
	return []model.AccountID{c.AccountID}, nil
}

// bookAccount is the account the address book a create names (or the first writable one)
// belongs to.
func (d Deps) bookAccount(ctx context.Context, req commands.Request) ([]model.AccountID, error) {
	b, err := d.targetBook(ctx, req.Params["book"])
	if err != nil {
		return nil, nil
	}
	return []model.AccountID{b.AccountID}, nil
}
