// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"slices"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/schemas.golden.json from the tools listed now")

// Clients keep the tool list they read once, so a tool's schema changing is a change an agent
// already connected never sees: every change to it is made on purpose, here. The tools are the
// open build's, over its own catalog.
func TestSchemasMatchGolden(t *testing.T) {
	got, err := json.MarshalIndent(openTools(t, &fakeDaemon{}), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	const golden = "testdata/schemas.golden.json"
	if *update {
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run go test -update once)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the tool schemas changed; if on purpose, run go test ./client/mcp/ -run TestSchemasMatchGolden -update\n%s", got)
	}
}

// What hands every password and key to the program that asks (a setup file, or a setup sent to a
// device that program may hold the code of) is run by no tool: an agent never gets it.
func TestNoToolHandsTheSetupToTheAgent(t *testing.T) {
	for _, tl := range registered() {
		for _, name := range []string{"setup.export", "setup.send", "setup.download", "setup.upload"} {
			if slices.Contains(tl.Uses, name) {
				t.Errorf("%s runs %s", tl.Name, name)
			}
		}
	}
}

// Tools, which a build's own golden file is made from, are exactly what an MCP client lists.
func TestToolsAreWhatAClientLists(t *testing.T) {
	cat := openCatalog()
	listed, err := json.Marshal(openTools(t, &fakeDaemon{}))
	if err != nil {
		t.Fatal(err)
	}
	made, err := Tools(cat)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(made)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, listed) {
		t.Errorf("Tools:\n%s\nlisted:\n%s", got, listed)
	}
}
