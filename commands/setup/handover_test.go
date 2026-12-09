// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/commands/transfer"
	"github.com/outwright/outwright-engine/protocol"
)

// runOwned is run as the transport runs a command on the owner's own connection (owned) or another.
func runOwned(t *testing.T, d Deps, params map[string]string, owned bool, sink commands.Sink) (commands.Result, error) {
	t.Helper()
	r := commands.NewRegistry()
	d.Transfers = transfer.New()
	for _, s := range Commands(d) {
		r.Add(s)
	}
	spec, resolved, err := r.Resolve("setup.import", params)
	if err != nil {
		t.Fatal(err)
	}
	return spec.Run(context.Background(), commands.Request{Params: resolved, Owner: owned}, sink)
}

// The phone's handover, on the owner's own connection, asks nothing: every account comes, each
// difference keeps what is here (a handover tried again never takes back the owner's changes), and
// the parts are told it is the handover.
func TestHandoverImportAsksNothing(t *testing.T) {
	data, pass := exportFile(t)
	here := &testPart{differences: twoDifferences()}
	o := &owner{answer: answering()}
	_, err := runOwned(t, Deps{Exchange: exchangeOf(here)},
		map[string]string{"data": data, "passphrase": pass, "handover": protocol.BoolYes}, true, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.asked) != 0 {
		t.Fatalf("asked %d questions", len(o.asked))
	}
	imports := here.imports()
	if len(imports) != 1 || !imports[0].Handover || imports[0].Replaces("servers:pat") || imports[0].Replaces("signature:pat") ||
		imports[0].LeavesOff("pat@example.org") {
		t.Fatalf("imported %+v", imports)
	}
}

// handover on any other connection is an ordinary import: the list and each difference are asked.
func TestHandoverOnlyOnOwner(t *testing.T) {
	data, pass := exportFile(t)
	here := &testPart{differences: twoDifferences()}
	o := &owner{answer: answering(protocol.Answer{Text: protocol.AnswerUse}, protocol.Answer{Text: protocol.AnswerKeep},
		protocol.Answer{Text: protocol.AnswerKeep})}
	if _, err := runOwned(t, Deps{Exchange: exchangeOf(here)},
		map[string]string{"data": data, "passphrase": pass, "handover": protocol.BoolYes}, false, o); err != nil {
		t.Fatal(err)
	}
	if len(o.asked) != 3 {
		t.Fatalf("asked %d, want 3", len(o.asked))
	}
	if imports := here.imports(); len(imports) != 1 || imports[0].Handover {
		t.Fatalf("imported %+v", imports)
	}
}
