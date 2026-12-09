// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

type tenantProvider struct{ tokens *accounts.Tokens }

func (tenantProvider) ID() model.ProviderID           { return "tenant-test" }
func (p tenantProvider) Tokens() accounts.TokenSource { return p.tokens }

// The tenant a renewal names is kept on the stored account, and only the tenant: an edit made at
// the same time stays, and an account removed meanwhile stays removed.
func TestKeepTenantsKeepsTheTenantAlone(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	e := model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
	a := model.NewAccount(model.NewAccountID(), "a@example.org", e, e)
	if err := db.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	tokens := &accounts.Tokens{}
	keepTenants(accounts.NewRegistry(tenantProvider{tokens: tokens}), db)
	if tokens.KeepTenant == nil {
		t.Fatal("no hook set")
	}
	renamed := a
	renamed.Label = "Work"
	if err := db.SaveAccount(context.Background(), renamed); err != nil {
		t.Fatal(err)
	}
	tokens.KeepTenant(context.Background(), a.ID, "t-1")
	got, err := db.Account(context.Background(), a.ID)
	if err != nil || got.Tenant != "t-1" || got.Label != "Work" {
		t.Errorf("account = %+v, %v", got, err)
	}
	if err := db.RemoveAccount(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	tokens.KeepTenant(context.Background(), a.ID, "t-2")
	if _, err := db.Account(context.Background(), a.ID); err == nil {
		t.Error("the removed account came back")
	}
}
