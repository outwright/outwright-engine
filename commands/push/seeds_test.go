// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"testing"

	"github.com/outwright/outwright-engine/commands"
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

// pushIncludedSeeds are FuzzPushIncluded's seeds, run as unit cases by TestPushIncludedSeeds.
func pushIncludedSeeds(_ testing.TB, add func(value string)) {
	for _, v := range []string{"yes", "no", "", "true", "YES", "yes\n", "\x00"} {
		add(v)
	}
}

func TestPushIncludedSeeds(t *testing.T) {
	pushIncludedSeeds(t, func(value string) { checkPushIncluded(t, value) })
}

// checkPushIncluded is push.included given value: refused when it does not resolve, else taken,
// the service told exactly what the answer says, and a first tell answered as a change.
func checkPushIncluded(t *testing.T, value string) {
	fx := newFixture(t, true)
	spec, resolved, err := fx.reg.Resolve("push.included", map[string]string{"included": value})
	if err != nil {
		return
	}
	r, err := spec.Run(ctx, commands.Request{Params: resolved, Owner: true}, nil)
	if err != nil {
		t.Fatalf("included %q: %v", value, err)
	}
	told := fx.svc.included
	if answer := payload[IncludedAnswer](t, r); told == nil || answer.Included != *told || !answer.Changed {
		t.Fatalf("included %q: told %v, answered %+v", value, told, r.Payload)
	}
}

// pushWaitSeeds are FuzzPushWait's seeds, run as unit cases by TestPushWaitSeeds.
func pushWaitSeeds(_ testing.TB, add func(command, value string)) {
	for _, v := range []string{"yes", "no", "", "NO", "no\n", "\x00"} {
		add("push.enable", v)
		add("push.disable", v)
	}
}

func TestPushWaitSeeds(t *testing.T) {
	pushWaitSeeds(t, func(command, value string) { checkPushWait(t, command, value) })
}

// checkPushWait is a switch given wait as value: refused when it does not resolve, else answered,
// with no a wish kept for the service to carry out and yes the switch made.
func checkPushWait(t *testing.T, command, value string) {
	if command != "push.enable" && command != "push.disable" {
		return
	}
	fx := newFixture(t, true)
	spec, resolved, err := fx.reg.Resolve(command, map[string]string{"account": string(fx.account.ID), "wait": value})
	if err != nil {
		return
	}
	on := command == "push.enable"
	r, err := spec.Run(ctx, commands.Request{Params: resolved, Owner: true}, nil)
	if got := payload[SwitchAnswer](t, r); err != nil || got.Enabled != on {
		t.Fatalf("%s wait %q: %+v %v", command, value, got, err)
	}
	fx.svc.mu.Lock()
	defer fx.svc.mu.Unlock()
	wished, kept := fx.svc.wished[fx.account.ID]
	if later := resolved["wait"] == protocol.BoolNo; later != kept || kept && wished != on {
		t.Fatalf("%s wait %q: wish %v %v", command, value, wished, kept)
	}
}
