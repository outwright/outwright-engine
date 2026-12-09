// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"fmt"
	"strings"

	"github.com/outwright/outwright-engine/model"
)

// An account's servers and user name changed on one device: the owner chooses whether this one
// takes them. Only these three fields; the account's id, mail and switches stay.

func serversID(address string) string { return "servers:" + address }

// serversDifference is the servers of an account here and the file's, the same kind of account
// with the same provider, when they differ.
func (p *AccountsPart) serversDifference(here, file model.Account) (Difference, bool) {
	if here.Auth != file.Auth || here.Provider != file.Provider {
		return Difference{}, false
	}
	mine, theirs := serversOf(here), serversOf(file)
	if mine == theirs {
		return Difference{}, false
	}
	return Difference{Kind: DifferenceServers, Part: AccountsPartName, Label: file.Email,
		ID: serversID(strings.ToLower(here.Email)), Here: serversShown(here), There: serversShown(file),
		State: DifferenceState(mine, theirs)}, true
}

// withServers is the account here with the file's servers when the owner chose them; false to
// keep its own.
func (p *AccountsPart) withServers(here, file model.Account, c Choices) (model.Account, bool) {
	if !c.Replaces(serversID(strings.ToLower(here.Email))) {
		return model.Account{}, false
	}
	if _, differs := p.serversDifference(here, file); !differs {
		return model.Account{}, false
	}
	here.IMAP, here.SMTP, here.User = file.IMAP, file.SMTP, file.User
	return here, true
}

// serversOf is the three fields as one text, to compare and to digest. A host name is the same in
// any case (RFC 4343); a user name is the server's to compare, so it is kept as typed.
func serversOf(a model.Account) string {
	endpoint := func(e model.Endpoint) string {
		return fmt.Sprintf("%s\x00%d\x00%s", strings.ToLower(e.Host), e.Port, e.Security)
	}
	return endpoint(a.IMAP) + "\x01" + endpoint(a.SMTP) + "\x01" + a.User
}

// serversShown is the three fields as the owner is shown them.
func serversShown(a model.Account) string {
	return fmt.Sprintf("IMAP %s:%d (%s), SMTP %s:%d (%s), %s", a.IMAP.Host, a.IMAP.Port, a.IMAP.Security,
		a.SMTP.Host, a.SMTP.Port, a.SMTP.Security, a.User)
}
