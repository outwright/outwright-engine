// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"testing"

	"github.com/outwright/outwright-engine/protocol"
	pushsvc "github.com/outwright/outwright-engine/services/push"
)

// pushParamsSeeds are FuzzPushParams's seeds, run as unit cases by TestPushParamsSeeds.
func pushParamsSeeds(_ testing.TB, add func(token string, join string)) {
	add("qw==", "https://push.example.org/v1/channels/c1/plain")
	add("", "::")
	add("!!!!", "http://[::1")
}

func TestPushParamsSeeds(t *testing.T) {
	pushParamsSeeds(t, func(token string, join string) { checkPushParams(t, token, join) })
}

func checkPushParams(t *testing.T, token string, join string) {
	fx := newFixture(t, true)
	if _, err := fx.run("push.token", map[string]string{"token": token}, true); err != nil && code(err) != protocol.CodeResolveFailed {
		t.Fatalf("token %q: %v", token, err)
	}
	params := map[string]string{"account": string(fx.account.ID), "join": join}
	if _, err := fx.run("push.address", params, true); err != nil && code(err) != pushsvc.CodeUnknownAddress {
		t.Fatalf("join %q: %v", join, err)
	}
}
