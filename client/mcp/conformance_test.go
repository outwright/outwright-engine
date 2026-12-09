// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/protocol"
)

// The specification's own schema of every protocol version the shim speaks, from
// github.com/modelcontextprotocol/modelcontextprotocol (testdata/mcp-spec/<version>.json). A
// client that validates strictly refuses an answer that breaks it, and a lenient one never says.
var specVersions = []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"}

var (
	validatorsMu sync.Mutex
	validators   = map[string]*jsonschema.Resolved{}
)

func validator(t *testing.T, version, def string) *jsonschema.Resolved {
	t.Helper()
	validatorsMu.Lock()
	defer validatorsMu.Unlock()
	if r, ok := validators[version+" "+def]; ok {
		return r
	}
	b, err := os.ReadFile("testdata/mcp-spec/" + version + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	defs := "definitions"
	if _, ok := doc["$defs"]; ok {
		defs = "$defs"
	}
	doc["$ref"] = "#/" + defs + "/" + def
	b, _ = json.Marshal(doc)
	var s jsonschema.Schema
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	r, err := s.Resolve(nil)
	if err != nil {
		t.Fatalf("%s %s: %v", version, def, err)
	}
	validators[version+" "+def] = r
	return r
}

// stdio is the shim served over a pair of pipes, spoken to line by line as an MCP client does.
type stdio struct {
	t   *testing.T
	in  *io.PipeWriter
	out *bufio.Scanner
	id  int
}

func serveStdio(t *testing.T, d Daemon) *stdio {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() { _ = serve(ctx, d, inR, outW) }()
	t.Cleanup(func() { cancel(); _ = inW.Close(); _ = outR.Close() })
	sc := bufio.NewScanner(outR)
	sc.Buffer(make([]byte, 1<<20), 1<<22)
	return &stdio{t: t, in: inW, out: sc}
}

func (s *stdio) send(method string, params any) map[string]any {
	s.t.Helper()
	s.id++
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": s.id, "method": method, "params": params})
	if _, err := s.in.Write(append(b, '\n')); err != nil {
		s.t.Fatal(err)
	}
	for s.out.Scan() {
		var m map[string]any
		if err := json.Unmarshal(s.out.Bytes(), &m); err != nil {
			s.t.Fatalf("not JSON on stdout: %q", s.out.Text())
		}
		if id, ok := m["id"].(float64); ok && int(id) == s.id {
			return m
		}
	}
	s.t.Fatalf("%s: no answer", method)
	return nil
}

func (s *stdio) notify(method string) {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method})
	_, _ = s.in.Write(append(b, '\n'))
}

func TestAnswersFollowTheMCPSchemaOfEveryProtocolVersion(t *testing.T) {
	cat := openCatalog()
	d := &fakeDaemon{catalog: &cat, answer: func(req protocol.CommandRequest) protocol.Event {
		switch req.Command {
		case "mail.unread_count":
			return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Payload: json.RawMessage(`{"unread":1}`)}
		case "mail.list":
			return protocol.Event{Type: protocol.TypeError, JobID: "j1", Code: protocol.CodeDeclined, Msg: "no"}
		case "mail.read":
			return protocol.Event{Type: protocol.TypeError, JobID: "j1", Code: protocol.CodeResolveFailed, Msg: "no m9"}
		}
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Answer: "Found.", Next: "c2",
			Payload: json.RawMessage(`{"messages":[{"id":"m1","subject":"Hi"}]}`)}
	}}
	calls := []struct {
		tool    string
		args    map[string]any
		wantErr bool
	}{
		{"check_mail", map[string]any{}, false},
		{"find_mail", map[string]any{"query": "from:a"}, false},
		{"find_mail", map[string]any{}, false},
		{"read_mail", map[string]any{"id": "m9"}, true},
	}
	for _, version := range specVersions {
		t.Run(version, func(t *testing.T) {
			s := serveStdio(t, d)
			check := func(what, def string, m map[string]any) {
				t.Helper()
				res, ok := m["result"]
				if !ok {
					t.Fatalf("%s answered %v, want a result", what, m)
				}
				b, _ := json.Marshal(res)
				var v any
				_ = json.Unmarshal(b, &v)
				if err := validator(t, version, def).Validate(v); err != nil {
					t.Errorf("%s breaks the MCP %s schema (%s): %v", what, version, def, err)
				}
			}
			check("initialize", "InitializeResult", s.send("initialize", map[string]any{
				"protocolVersion": version, "capabilities": map[string]any{},
				"clientInfo": map[string]any{"name": "spec-test", "version": "1"},
			}))
			s.notify("notifications/initialized")
			check("tools/list", "ListToolsResult", s.send("tools/list", map[string]any{}))
			for _, c := range calls {
				what := fmt.Sprintf("tools/call %s", c.tool)
				m := s.send("tools/call", map[string]any{"name": c.tool, "arguments": c.args})
				res, _ := m["result"].(map[string]any)
				if isErr, _ := res["isError"].(bool); isErr != c.wantErr {
					t.Errorf("%s: isError = %v, want %v", what, isErr, c.wantErr)
				}
				check(what, "CallToolResult", m)
			}
		})
	}
}

var _ = sdk.Implementation{}
