// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestMeGivesTheMailboxsAddresses(t *testing.T) {
	server, client, _ := withGraph(t)
	server.SetMe("anna@example.org", "SMTP:anna@example.org", "smtp:Info@example.org", "X500:/o=Org/cn=anna", "sip:anna@example.org")
	got, err := client.MeAddresses(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"anna@example.org", "Info@example.org"}) {
		t.Fatalf("got %v", got)
	}
}

func TestMeWithoutProxyAddressesIsItsMail(t *testing.T) {
	server, client, _ := withGraph(t)
	server.SetMe("anna@example.org")
	if got, err := client.MeAddresses(context.Background()); err != nil || !reflect.DeepEqual(got, []string{"anna@example.org"}) {
		t.Fatalf("got %v %v", got, err)
	}
}

func TestMeRefusedIsForbidden(t *testing.T) {
	server, client, _ := withGraph(t)
	server.SetMe("anna@example.org")
	server.FailNext(403)
	if _, err := client.MeAddresses(context.Background()); !errors.Is(err, ErrForbidden) {
		t.Fatalf("got %v", err)
	}
}

// meAddressesSeeds are FuzzMeAddresses's seeds, run as unit cases by TestMeAddressesSeeds.
func meAddressesSeeds(_ testing.TB, add func(b []byte)) {
	add([]byte(`{"mail":"a@example.org","proxyAddresses":["SMTP:a@example.org","smtp:b@example.org"]}`))
	add([]byte(`{"proxyAddresses":[7,null,"smtp:"]}`))
}

func TestMeAddressesSeeds(t *testing.T) {
	meAddressesSeeds(t, func(b []byte) { checkMeAddresses(t, b) })
}

func checkMeAddresses(t *testing.T, b []byte) { _, _ = parseMe(b) }
