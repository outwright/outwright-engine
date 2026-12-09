// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/protocol"
)

var updateContract = flag.Bool("update-contract", false, "rewrite testdata/contract.golden.json from the catalog and the answers now")

// contract is what the Swift client and its fakes are held to (Tests/OutwrightUITests
// EngineContractTests and ScriptedEngine): every command of the open build with its class and
// params, and every field name an answer, an event or a broadcast of the engine's can carry.
type contract struct {
	Commands []contractCommand `json:"commands"`
	Fields   []string          `json:"fields"`
}

type contractCommand struct {
	Name         string          `json:"name"`
	Class        protocol.Class  `json:"class"`
	NotForAgents bool            `json:"not_for_agents,omitempty"`
	Params       []contractParam `json:"params"`
}

type contractParam struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	Required bool     `json:"required,omitempty"`
	Choices  []string `json:"choices,omitempty"`
}

// The contract golden changes only on purpose: a command, a param or an answer's field added,
// renamed or gone is a change the Swift side must follow, and its tests fail until it does.
func TestTheContractMatchesGolden(t *testing.T) {
	cat := compose.Registry("", "open", nil, nil, nil, nil, nil, nil).Catalog("open")
	got := contractJSON(t, cat, "..")
	const golden = "testdata/contract.golden.json"
	if *updateContract {
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run go test ./compose/ -run TestTheContractMatchesGolden -update-contract once)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("the contract changed; if on purpose, run go test ./compose/ -run TestTheContractMatchesGolden -update-contract")
	}
}

// contractJSON is the catalog's commands and the json field names of the module at root, as the
// golden keeps them.
func contractJSON(t *testing.T, cat protocol.Catalog, root string) []byte {
	t.Helper()
	c := contract{Fields: fieldNames(t, root)}
	for _, cmd := range cat.Commands {
		entry := contractCommand{Name: cmd.Name, Class: cmd.Class, NotForAgents: cmd.NotForAgents, Params: []contractParam{}}
		for _, p := range cmd.Params {
			entry.Params = append(entry.Params, contractParam{Name: p.Name, Kind: p.Kind, Required: p.Required, Choices: p.Choices})
		}
		c.Commands = append(c.Commands, entry)
	}
	slices.SortFunc(c.Commands, func(a, b contractCommand) int { return strings.Compare(a.Name, b.Name) })
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(b, '\n')
}

// skippedDirs are the parts of the module whose JSON is not the engine's protocol: other
// services' wire formats, the fakes, the command line and the clients.
var skippedDirs = []string{"adapters", "fakes", "cmd", "client", "testdata"}

// fieldNames are every json tag's name on a struct field, and every key of a map[string]any
// literal (a payload made in place) or a string key set by index in an assignment, in the
// module's code outside skippedDirs and its tests.
func fieldNames(t *testing.T, root string) []string {
	t.Helper()
	seen := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if rel, _ := filepath.Rel(root, path); slices.Contains(skippedDirs, strings.Split(filepath.ToSlash(rel), "/")[0]) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Field:
				if n.Tag != nil {
					tag, _ := strconv.Unquote(n.Tag.Value)
					if name, _, _ := strings.Cut(reflect.StructTag(tag).Get("json"), ","); name != "" && name != "-" {
						seen[name] = true
					}
				}
			case *ast.AssignStmt:
				for _, lhs := range n.Lhs {
					if index, ok := lhs.(*ast.IndexExpr); ok {
						if lit, ok := index.Index.(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if s, err := strconv.Unquote(lit.Value); err == nil {
								seen[s] = true
							}
						}
					}
				}
			case *ast.CompositeLit:
				if m, ok := n.Type.(*ast.MapType); ok {
					key, _ := m.Key.(*ast.Ident)
					value, _ := m.Value.(*ast.Ident)
					if key != nil && value != nil && key.Name == "string" && value.Name == "any" {
						for _, e := range n.Elts {
							if kv, ok := e.(*ast.KeyValueExpr); ok {
								if lit, ok := kv.Key.(*ast.BasicLit); ok && lit.Kind == token.STRING {
									if s, err := strconv.Unquote(lit.Value); err == nil {
										seen[s] = true
									}
								}
							}
						}
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}
