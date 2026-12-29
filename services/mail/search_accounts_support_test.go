// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// anotherAccount adds an account at address on a fake IMAP server of its own (with the usual
// Sent, Drafts and Trash) to the harness's store, and answers it and its server.
func (h *harness) anotherAccount(address string) (model.Account, *imapserver.Server) {
	h.t.Helper()
	srv := imapserver.Start(h.t, imapserver.Options{})
	srv.AddFolder("Sent", `\Sent`)
	srv.AddFolder("Drafts", `\Drafts`)
	srv.AddFolder("Trash", `\Trash`)
	a := model.NewAccount(model.NewAccountID(), address,
		model.Endpoint{Host: srv.Host(), Port: srv.Port(), Security: h.account.IMAP.Security}, h.account.SMTP)
	a.User = imapserver.User
	must(h.t, h.store.SaveAccount(ctx(), a))
	must(h.t, h.secrets.Set(accounts.PasswordKey(a.ID), model.NewSecret(imapserver.Password)))
	return a, srv
}
