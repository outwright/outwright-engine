// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts_test

import (
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

// The command line reaches the contacts under one noun, contacts.
func TestTheContactsCommandLinePaths(t *testing.T) {
	f := newFixture(t)
	for name, path := range map[string]string{
		"contacts.search": "contacts", "contacts.get": "contacts show", "contacts.create": "contacts add",
		"contacts.update": "contacts edit", "contacts.delete": "contacts delete", "contacts.conflicts": "contacts conflicts",
		"contacts.resolve": "contacts resolve", "contacts.books": "contacts books",
	} {
		spec, ok := f.registry.Lookup(name)
		if !ok {
			t.Errorf("%s is not catalogued", name)
			continue
		}
		if spec.CLIPath != path {
			t.Errorf("%s: path %q, want %q", name, spec.CLIPath, path)
		}
	}
}

// A contact's options read as a person says them, an address or a number given once per option;
// the search's words and a new contact's name need no option.
func TestTheContactOptionsAtTheCommandLine(t *testing.T) {
	f := newFixture(t)
	want := map[string]string{"given_name": "first-name", "family_name": "last-name", "display_name": "name",
		"title": "job-title", "organization": "company", "emails": "email", "phones": "phone"}
	for _, name := range []string{"contacts.create", "contacts.update"} {
		spec, _ := f.registry.Lookup(name)
		for wire, cli := range want {
			i := slices.IndexFunc(spec.Params, func(p protocol.Param) bool { return p.Name == wire })
			if i < 0 {
				t.Fatalf("%s has no %s", name, wire)
			}
			p := spec.Params[i]
			if p.CLIName != cli {
				t.Errorf("%s %s: --%s, want --%s", name, wire, p.CLIName, cli)
			}
			if (wire == "emails" || wire == "phones") != p.Repeat {
				t.Errorf("%s %s: repeat %v", name, wire, p.Repeat)
			}
		}
	}
	positional := map[string]string{"contacts.search": "query", "contacts.create": "display_name", "contacts.get": "id",
		"contacts.update": "id", "contacts.delete": "id", "contacts.resolve": "id"}
	for name, wire := range positional {
		spec, _ := f.registry.Lookup(name)
		i := slices.IndexFunc(spec.Params, func(p protocol.Param) bool { return p.Positional == 1 })
		if i < 0 || spec.Params[i].Name != wire {
			t.Errorf("%s: the first word is not %s", name, wire)
		}
	}
	create, _ := f.registry.Lookup("contacts.create")
	if i := slices.IndexFunc(create.Params, func(p protocol.Param) bool { return p.Name == "book" }); i < 0 || create.Params[i].Of != protocol.OfBook {
		t.Error("a new contact's book is not taken by name")
	}
	resolve, _ := f.registry.Lookup("contacts.resolve")
	if i := slices.IndexFunc(resolve.Params, func(p protocol.Param) bool { return p.Name == "keep" }); i < 0 || resolve.Params[i].CLIChoices["server"] != "theirs" {
		t.Error("--keep server is not the server's version")
	}
}
