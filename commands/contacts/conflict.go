// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"context"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// The owner's edits the server's newer card met (a 412), held beside it as the app's conflict
// banner shows them: contacts.conflicts lists them, and contacts.resolve keeps the owner's version
// (Apply again) or the server's (Discard).

// conflictRead is contacts.conflicts.
func conflictRead(d Deps) commands.Spec {
	return commands.Spec{
		Command: protocol.Command{
			Name: "contacts.conflicts", CLIPath: "contacts conflicts", Title: "List contact conflicts", Group: group,
			Summary: "Show your contact changes that clashed with a newer version on the server. Both versions are shown.",
			Class:   protocol.ClassRead, Read: true,
			Trusted: contactTrusted,
		},
		Run: d.conflicts,
	}
}

// conflictChange is contacts.resolve.
func conflictChange(d Deps) commands.Spec {
	return commands.Spec{
		Command: protocol.Command{
			Name: "contacts.resolve", CLIPath: "contacts resolve", Title: "Resolve a contact conflict", Group: group,
			Summary: "Settle a clash: keep your version of the contact (sent again) or the server's (yours dropped).",
			Class:   protocol.ClassChange,
			Params: []protocol.Param{idParam,
				{Name: "keep", Kind: protocol.KindString, Required: true, Choices: []string{"mine", "theirs"},
					CLIChoices: map[string]string{"server": "theirs"}, Help: "Which version to keep: mine or server"}},
			Trusted: contactTrusted,
		},
		Prepare:  commands.TheirsIsDelete,
		Run:      d.resolve,
		Accounts: d.contactAccount,
	}
}

func (d Deps) conflicts(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
	all, err := d.DAV.ContactConflicts(ctx)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	answer := ConflictsAnswer{Conflicts: make([]Conflict, 0, len(all))}
	for _, c := range all {
		server := row(c, true)
		// Each version alone: the conflict is the two side by side.
		server.Conflict = nil
		mine := c
		mine.Details, mine.Conflict = *c.Conflict, nil
		own := row(mine, true)
		answer.Conflicts = append(answer.Conflicts, Conflict{ID: server.ID, Account: server.Account, Book: server.Book,
			Server: server, Mine: own})
	}
	return commands.Result{Payload: answer, Answer: count(len(answer.Conflicts), "conflict")}, nil
}

func (d Deps) resolve(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := contactID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	var c model.Contact
	text := "Kept the server's version."
	if req.Params["keep"] == "mine" {
		c, err = d.DAV.ApplyContactConflictAgain(ctx, id)
		text = "Kept your version; it is sent again."
	} else {
		c, err = d.DAV.DiscardContactConflict(ctx, id)
	}
	if err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(c.AccountID)
	return d.answerContact(ctx, id, text)
}
