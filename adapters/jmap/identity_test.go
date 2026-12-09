// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestIdentitiesReadsPrimaryAccount(t *testing.T) {
	f, host := startServer(t)
	f.identities = []map[string]string{
		{"id": "i1", "email": "anna@example.org", "name": "Anna"},
		{"id": "i2", "email": "*@example.org", "name": ""},
		{"id": "i3", "email": "info@example.org", "name": "Info"},
	}
	got, err := discover(t, host).Identities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Identity{{Email: "anna@example.org", Name: "Anna"}, {Email: "*@example.org"}, {Email: "info@example.org", Name: "Info"}}
	if !reflect.DeepEqual(got, want) || f.idAccount != "A1" {
		t.Fatalf("got %+v for %q", got, f.idAccount)
	}
}

func TestIdentitiesNoSubmission(t *testing.T) {
	_, host := startServer(t)
	if _, err := discover(t, host).Identities(context.Background()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestIdentitiesAnotherMethodsAnswerIsRefused(t *testing.T) {
	f, host := startServer(t)
	f.identities = []map[string]string{}
	f.idAnswer = `{"methodResponses":[["error",{"type":"unknownMethod"},"0"]]}`
	if _, err := discover(t, host).Identities(context.Background()); !errors.Is(err, ErrRefused) {
		t.Fatalf("got %v", err)
	}
}

// identitiesSeeds are FuzzIdentities's seeds, run as unit cases by TestIdentitiesSeeds.
func identitiesSeeds(_ testing.TB, add func(body string)) {
	add(`{"methodResponses":[["Identity/get",{"list":[{"email":"a@example.org","name":"A"}]},"0"]]}`)
	add(`{"methodResponses":[]}`)
	add(`{"methodResponses":[["Identity/get",{"list":[{"email":7}]},"0"]]}`)
}

func TestIdentitiesSeeds(t *testing.T) {
	identitiesSeeds(t, func(body string) { checkIdentities(t, body) })
}

func checkIdentities(t *testing.T, body string) {
	_, _ = readIdentities([]byte(body))
}
