// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestSecretNeverPrintsItsValue(t *testing.T) {
	s := NewSecret("hunter2")
	if s.Reveal() != "hunter2" {
		t.Fatal("Reveal lost the value")
	}
	var outs []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		outs = append(outs, fmt.Sprintf(verb, s), fmt.Sprintf(verb, struct{ P Secret }{s}))
	}
	b, err := json.Marshal(map[string]any{"p": s})
	if err != nil {
		t.Fatal(err)
	}
	outs = append(outs, string(b))
	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "p", s)
	slog.New(slog.NewTextHandler(&logged, nil)).Info("x", "p", s)
	outs = append(outs, logged.String())
	for _, o := range outs {
		if strings.Contains(o, "hunter2") || strings.Contains(o, "68756e74657232") {
			t.Fatalf("the value leaked: %s", o)
		}
	}
}

// A Secret held in an unexported field of another struct: fmt and slog cannot call its methods
// there, and must still not find the value.
func TestSecretInAnUnexportedFieldNeverPrints(t *testing.T) {
	type account struct {
		name string
		pw   Secret
	}
	a := account{name: "a1", pw: NewSecret("hunter2")}
	var outs []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		outs = append(outs, fmt.Sprintf(verb, a), fmt.Sprintf(verb, &a))
	}
	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "a", a)
	slog.New(slog.NewTextHandler(&logged, nil)).Info("x", "a", a)
	outs = append(outs, logged.String())
	for _, o := range outs {
		if strings.Contains(o, "hunter2") {
			t.Fatalf("the value leaked: %s", o)
		}
	}
	if a.pw.Reveal() != "hunter2" {
		t.Fatal("Reveal lost the value")
	}
}
