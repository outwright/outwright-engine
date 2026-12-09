// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
	setupservice "github.com/outwright/outwright-engine/services/setup"
)

// failure is why a setup command failed, as its error's payload says it.
func failure(t *testing.T, err error) (code, why string) {
	t.Helper()
	var f *commands.Failure
	if !errors.As(err, &f) {
		t.Fatalf("not a failure with a code: %v", err)
	}
	var payload struct {
		Failure string `json:"failure"`
	}
	if len(f.Payload) > 0 {
		if err := json.Unmarshal(f.Payload, &payload); err != nil {
			t.Fatal(err)
		}
	}
	return f.Code, payload.Failure
}

// A setup that fails says why in its payload, so the screen shows the owner what went wrong:
// the wrong passphrase, words not of the list, a damaged file, a code that is none, no way to
// look for the other device. (A code for the other way: TestADirectMoveTellsTheOwnerItsSteps.)
func TestASetupFailureSaysWhyInItsPayload(t *testing.T) {
	data, _ := exportFile(t)
	d := Deps{Exchange: exchangeOf(&testPart{})}
	o := &owner{answer: answering()}
	cases := []struct {
		name, command string
		params        map[string]string
		code, why     string
	}{
		{"wrong passphrase", "setup.import", map[string]string{"data": data, "passphrase": "abacus abdomen abdominal abide abiding ability"},
			protocol.FailedCode("setup.import"), "wrongPassphrase"},
		{"not a passphrase", "setup.import", map[string]string{"data": data, "passphrase": "  "}, protocol.CodeResolveFailed, "notAPassphrase"},
		{"too weak", "setup.export", map[string]string{"passphrase": "hunter2"}, protocol.CodeResolveFailed, "weakPassphrase"},
		{"damaged", "setup.import", map[string]string{"data": base64.StdEncoding.EncodeToString([]byte("not a setup")),
			"passphrase": "abacus abdomen abdominal abide abiding ability"}, protocol.FailedCode("setup.import"), "malformed"},
		{"not a code", "setup.send", map[string]string{"code": "OWSETUP:not a code"}, protocol.CodeResolveFailed, "notACode"},
		{"no neighbours", "setup.pair", nil, protocol.FailedCode("setup.pair"), "noNeighbours"},
	}
	for _, c := range cases {
		_, err := run(t, d, c.command, c.params, context.Background(), o)
		if code, why := failure(t, err); code != c.code || why != c.why {
			t.Errorf("%s: %s, %q", c.name, code, why)
		}
	}
}

// setup.items is what a setup made now would carry, read without a secret: what the screens list
// before the owner unlocks.
func TestSetupItemsIsWhatASetupWouldCarry(t *testing.T) {
	res, err := run(t, Deps{Exchange: exchangeOf(&testPart{})}, "setup.items", nil, context.Background(), agent{})
	if err != nil {
		t.Fatal(err)
	}
	var answer struct {
		Items []setupservice.Item `json:"items"`
	}
	b, _ := json.Marshal(res.Payload)
	if err := json.Unmarshal(b, &answer); err != nil || !slices.Contains(answer.Items,
		setupservice.Item{Kind: setupservice.ItemAccount, Label: "bo@example.org"}) {
		t.Errorf("%s %v", b, err)
	}
}
