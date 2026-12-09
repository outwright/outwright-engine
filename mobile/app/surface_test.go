// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package app

import (
	"runtime"
	"testing"
)

// An engine the app holds no started one in (nil, or never started) answers an error from every
// call across gomobile, never a crash.
func TestAnEngineNotStartedAnswersErrors(t *testing.T) {
	for name, e := range map[string]*Engine{"nil": nil, "empty": {}} {
		if err := e.Suspend(10); err == nil {
			t.Errorf("%s: Suspend answered no error", name)
		}
		if err := e.Resume(); err == nil {
			t.Errorf("%s: Resume answered no error", name)
		}
		if _, err := e.RefreshAccount("a1", 0); err == nil {
			t.Errorf("%s: RefreshAccount answered no error", name)
		}
		if _, err := e.Pipe(); err == nil {
			t.Errorf("%s: Pipe answered no error", name)
		}
		e.Close()
	}
	var p *Pipe
	if _, err := p.Read(16); err == nil {
		t.Error("a nil pipe's Read answered no error")
	}
	if err := p.Write([]byte("x")); err == nil {
		t.Error("a nil pipe's Write answered no error")
	}
	p.Close()
}

// A read asks for at most what a read takes, whatever the app asks for: no allocation of any size.
func TestAReadAllocatesBoundedly(t *testing.T) {
	e, err := Start(home(t), nil, EmptyServices())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p, err := e.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := p.Read(1 << 30)
	runtime.ReadMemStats(&after)
	if err != nil || len(got) == 0 {
		t.Fatalf("read %d: %v", len(got), err)
	}
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 8<<20 {
		t.Fatalf("a read allocated %d octets", grew)
	}
}

// Build values read as values, or are refused with none kept.
func TestBuildValuesReadOrAreRefusedWhole(t *testing.T) {
	for _, raw := range []string{``, `{}`, `{"plan":"full","microsoft":"YES","relay":"https://relay.example.org/v1"}`,
		`{"plan":1}`, `[]`, `null`, `{"plan":"` + string(make([]byte, 1000)) + `"}`, `{`} {
		if b, err := readBuild([]byte(raw)); err != nil && b != (Build{}) {
			t.Fatalf("%q refused, and still values %+v", raw, b)
		}
	}
}
