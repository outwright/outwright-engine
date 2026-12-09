// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package composetest

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// SeedHome makes home with one account on the test's IMAP and SMTP servers (plain, on the
// loopback), for a test that opens an engine on it the way the phone does (mobile/app). It answers
// the account and the secret key its password is kept under, for the test's own keychain.
func SeedHome(t *testing.T, home string, imap, smtp Server, user string) (model.Account, string) {
	t.Helper()
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(home, "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	plain := string(lineconn.PlainLoopbackOnly)
	a := model.NewAccount(model.NewAccountID(), user,
		model.Endpoint{Host: imap.Host(), Port: imap.Port(), Security: plain},
		model.Endpoint{Host: smtp.Host(), Port: smtp.Port(), Security: plain})
	a.User = user
	if err := st.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	return a, accounts.PasswordKey(a.ID)
}
