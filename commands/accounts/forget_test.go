// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	accountscmd "github.com/outwright/outwright-engine/commands/accounts"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

// forgetSpec is accounts.forget over a test environment, with its secret store when withStore.
func forgetSpec(t *testing.T, withStore bool) (commands.Spec, *mailtest.Env) {
	t.Helper()
	env := mailtest.New(t)
	env.NoDAV()
	var forget accountscmd.SecretsRemover
	if withStore {
		forget = env.Secrets()
	}
	specs := accountscmd.Forget(accountscmd.Deps{Accounts: env.Accounts, Mail: env.Coordinator, Forget: forget})
	if len(specs) != 1 || specs[0].Name != "accounts.forget" || specs[0].CLIPath != "daemon forget" {
		t.Fatalf("specs %+v", specs)
	}
	return specs[0], env
}

// accounts.forget removes every secret the daemon keeps: the passwords, the tokens and any key.
func TestForgetRemovesEverySecret(t *testing.T) {
	spec, env := forgetSpec(t, true)
	secrets := env.Secrets()
	for _, k := range []string{"password/a1", "refresh/a2", "push/x"} {
		if err := secrets.Set(k, model.NewSecret("v")); err != nil {
			t.Fatal(err)
		}
	}
	res, err := spec.Run(context.Background(), commands.Request{Params: map[string]string{}}, &owner{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer == "" {
		t.Error("no answer")
	}
	if keys := secrets.Keys(); len(keys) != 0 {
		t.Errorf("left: %v", keys)
	}
}

// It is an accounts command, which the gate always asks the owner about, and says what it does.
func TestForgetIsAskedOfTheOwner(t *testing.T) {
	spec, _ := forgetSpec(t, false)
	if spec.Class != protocol.ClassAccounts || !spec.Destructive || spec.Confirm == nil {
		t.Fatalf("class %q, destructive %v, confirm %v", spec.Class, spec.Destructive, spec.Confirm != nil)
	}
	if ask := spec.Confirm(commands.Request{}); ask.Text == "" {
		t.Error("the owner is asked nothing")
	}
	if len(spec.Params) != 0 {
		t.Errorf("a parameter could change what is asked: %+v", spec.Params)
	}
}

// A daemon whose secret store cannot remove them all refuses, removing nothing.
func TestForgetWithoutAStoreThatCanIsRefused(t *testing.T) {
	spec, _ := forgetSpec(t, false)
	_, err := spec.Run(context.Background(), commands.Request{Params: map[string]string{}}, &owner{})
	if failCode(err) != protocol.CodeRefused {
		t.Fatalf("got %v", err)
	}
}
