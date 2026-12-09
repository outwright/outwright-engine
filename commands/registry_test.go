// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package commands

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

func spec(name string, class protocol.Class, params ...protocol.Param) Spec {
	return Spec{
		Command: protocol.Command{Name: name, Title: name, Group: "Test", Class: class, Read: class == protocol.ClassRead, Params: params},
		Run:     func(context.Context, Request, Sink) (Result, error) { return Result{}, nil },
	}
}

func code(err error) string {
	var f *Failure
	if errors.As(err, &f) {
		return f.Code
	}
	return ""
}

func mustPanic(t *testing.T, f func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("expected a panic at composition")
		}
	}()
	f()
}

func TestAddRefusesADuplicate(t *testing.T) {
	r := NewRegistry()
	r.Add(spec("mail.read", protocol.ClassRead))
	mustPanic(t, func() { r.Add(spec("mail.read", protocol.ClassRead)) })
}

func TestAddRefusesTheReservedNames(t *testing.T) {
	mustPanic(t, func() { NewRegistry().Add(spec("daemon.jobs", protocol.ClassRead)) })
	mustPanic(t, func() { NewRegistry().Add(spec(protocol.CommandCatalog, protocol.ClassRead)) })
}

func TestAddRefusesAnUnknownClass(t *testing.T) {
	mustPanic(t, func() { NewRegistry().Add(spec("x.y", protocol.Class("sometimes"))) })
}

func TestAddRefusesAReadThatIsNotOfClassRead(t *testing.T) {
	s := spec("x.y", protocol.ClassSend)
	s.Read = true
	mustPanic(t, func() { NewRegistry().Add(s) })
}

func TestCatalogIsSortedAndNamesEverything(t *testing.T) {
	r := NewRegistry()
	r.Add(Spec{Command: protocol.Command{Name: "b", Title: "Zed", Group: "Mail", Class: protocol.ClassRead, Read: true}, Run: spec("b", protocol.ClassRead).Run})
	r.Add(Spec{Command: protocol.Command{Name: "a", Title: "Alpha", Group: "Mail", Class: protocol.ClassRead, Read: true}, Run: spec("a", protocol.ClassRead).Run})
	r.Add(Spec{Command: protocol.Command{Name: "c", Title: "Any", Group: "Calendar", Class: protocol.ClassRead, Read: true}, Run: spec("c", protocol.ClassRead).Run})
	cat := r.Catalog("open")
	var order []string
	for _, c := range cat.Commands {
		order = append(order, c.Name)
		if !c.Available {
			t.Errorf("%s: every command is in every plan for now", c.Name)
		}
		if c.Trusted == nil {
			t.Errorf("%s: trusted is a list, never null", c.Name)
		}
	}
	if want := []string{"c", "commands", "a", "b"}; !slices.Equal(order, want) {
		t.Errorf("menu order %v, want sorted by group then title", order)
	}
	if !slices.IsSorted(cat.Names) {
		t.Errorf("names not sorted: %v", cat.Names)
	}
	for _, n := range []string{"a", "b", "c", "commands", protocol.ControlJobs, protocol.ControlAttach, protocol.ControlCancel, protocol.ControlLeave} {
		if !slices.Contains(cat.Names, n) {
			t.Errorf("names lack %q: %v", n, cat.Names)
		}
	}
}

func TestResolveUnknownCommand(t *testing.T) {
	_, _, err := NewRegistry().Resolve("nope", nil)
	if code(err) != protocol.CodeUnknownCommand {
		t.Fatalf("got %v", err)
	}
}

func TestResolveRefusesAnUndeclaredParam(t *testing.T) {
	r := NewRegistry()
	r.Add(spec("mail.read", protocol.ClassRead, protocol.Param{Name: "id", Kind: protocol.KindID, Required: true}))
	_, _, err := r.Resolve("mail.read", map[string]string{"id": "m1", "folder": "f1"})
	if code(err) != protocol.CodeResolveFailed {
		t.Fatalf("got %v", err)
	}
}

func TestResolveRefusesAMissingRequiredParam(t *testing.T) {
	r := NewRegistry()
	r.Add(spec("mail.read", protocol.ClassRead, protocol.Param{Name: "id", Kind: protocol.KindID, Required: true}))
	_, _, err := r.Resolve("mail.read", map[string]string{})
	if code(err) != protocol.CodeResolveFailed {
		t.Fatalf("got %v", err)
	}
}

func TestResolveRefusesABadValue(t *testing.T) {
	r := NewRegistry()
	r.Add(spec("x.list", protocol.ClassRead,
		protocol.Param{Name: "limit", Kind: protocol.KindInt},
		protocol.Param{Name: "send", Kind: protocol.KindBool},
		protocol.Param{Name: "order", Kind: protocol.KindString, Choices: []string{"new", "old"}},
		protocol.Param{Name: "after", Kind: protocol.KindDate},
		protocol.Param{Name: "files", Kind: protocol.KindObjects, Fields: []protocol.Param{{Name: "name", Kind: protocol.KindString}}}))
	for _, p := range []map[string]string{{"limit": "ten"}, {"send": "true"}, {"order": "random"}, {"after": "yesterday"}, {"after": "2026-11-27T25:00:00"},
		{"files": "a.txt"}, {"files": `{"name":"a.txt"}`}, {"files": `[{"name":"a.txt"`}} {
		if _, _, err := r.Resolve("x.list", p); code(err) != protocol.CodeResolveFailed {
			t.Errorf("%v: got %v", p, err)
		}
	}
	if _, _, err := r.Resolve("x.list", map[string]string{"limit": "10", "send": "yes", "order": "old", "after": "2026-11-18",
		"files": ` [{"name":"a.txt"}]`}); err != nil {
		t.Errorf("good values refused: %v", err)
	}
	for _, at := range []string{"2026-11-27T10:00:00", "2026-11-27T10:00:00+01:00", "2026-11-27T09:00:00Z"} {
		if _, _, err := r.Resolve("x.list", map[string]string{"after": at}); err != nil {
			t.Errorf("%s refused: %v", at, err)
		}
	}
}

func TestResolveFillsDefaults(t *testing.T) {
	r := NewRegistry()
	r.Add(spec("mail.write", protocol.ClassSend, protocol.Param{Name: "send", Kind: protocol.KindBool, Default: "no"}))
	_, params, err := r.Resolve("mail.write", nil)
	if err != nil || params["send"] != "no" {
		t.Fatalf("got %v %v", params, err)
	}
}

// A param refused for its value, undeclared or missing names the param at fault, so each client
// says which in its own terms.
func TestResolveNamesTheParamAtFault(t *testing.T) {
	r := NewRegistry()
	r.Add(spec("x.list", protocol.ClassRead,
		protocol.Param{Name: "limit", Kind: protocol.KindInt}, protocol.Param{Name: "id", Kind: protocol.KindID, Required: true}))
	for param, params := range map[string]map[string]string{
		"limit": {"id": "1", "limit": "ten"}, "folder": {"id": "1", "folder": "f"}, "id": {},
	} {
		_, _, err := r.Resolve("x.list", params)
		var f *Failure
		if !errors.As(err, &f) || f.Param != param {
			t.Errorf("%v: got %#v", params, err)
		}
	}
}

// A guard stops every command, catalogued before it was given or after, both when it is prepared
// (before the owner is asked) and when it runs; a command it lets through prepares and runs as
// before.
func TestGuardStopsEveryCommandBeforeItPreparesOrRuns(t *testing.T) {
	r := NewRegistry()
	prepared := false
	before := spec("t.before", protocol.ClassChange)
	before.Prepare = func(context.Context, Request) (any, error) { prepared = true; return "made", nil }
	r.Add(before)
	r.Guard(func(cmd protocol.Command, req Request) error {
		if cmd.Read || req.Owner {
			return nil
		}
		return Fail("stopped", "no")
	})
	r.Add(spec("t.after", protocol.ClassSend))
	r.Add(spec("t.read", protocol.ClassRead))
	for _, name := range []string{"t.before", "t.after"} {
		s, _, err := r.Resolve(name, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Prepare(context.Background(), Request{}); code(err) != "stopped" {
			t.Errorf("%s prepared: %v", name, err)
		}
		if _, err := s.Run(context.Background(), Request{}, nil); code(err) != "stopped" {
			t.Errorf("%s ran: %v", name, err)
		}
	}
	if prepared {
		t.Error("the guarded command's own Prepare ran")
	}
	s, _, _ := r.Resolve("t.before", nil)
	if v, err := s.Prepare(context.Background(), Request{Owner: true}); err != nil || v != "made" || !prepared {
		t.Errorf("let through: %v %v", v, err)
	}
	s, _, _ = r.Resolve("t.read", nil)
	if _, err := s.Run(context.Background(), Request{}, nil); err != nil {
		t.Errorf("read: %v", err)
	}
}
