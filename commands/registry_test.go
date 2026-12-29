// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package commands

import (
	"context"
	"errors"
	"slices"
	"strings"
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

type page struct {
	Query string `json:"q"`
	At    int64  `json:"i"`
}

// decodeCursorSeeds are FuzzDecodeCursor's seeds, run as unit cases by the registry scenario.
func decodeCursorSeeds(_ testing.TB, add func(text string)) {
	add("t1." + EncodeCursor("", page{At: 1}))
	add("t1.%%%")
}

func checkDecodeCursor(t *testing.T, text string) {
	var got page
	_ = DecodeCursor("t1.", text, &got)
}

// The registry every command is added to: what it admits, what it catalogues, how it resolves a
// request, how a guard stops commands, and the two small things beside it (the paging cursor and
// the notifications status).
func TestTheRegistryAdmitsAndResolves(t *testing.T) {
	r := NewRegistry()
	if !t.Run("a spec added is catalogued in sorted order naming every command", func(t *testing.T) {
		for _, c := range []struct{ name, title, group string }{{"b", "Zed", "Mail"}, {"a", "Alpha", "Mail"}, {"c", "Any", "Calendar"}} {
			r.Add(Spec{Command: protocol.Command{Name: c.name, Title: c.title, Group: c.group, Class: protocol.ClassRead, Read: true}, Run: spec(c.name, protocol.ClassRead).Run})
		}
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
	}) {
		return
	}
	if !t.Run("a duplicate, a reserved name, an unknown class and a read of another class are refused", func(t *testing.T) {
		mustPanic(t, func() { r.Add(spec("a", protocol.ClassRead)) })
		mustPanic(t, func() { NewRegistry().Add(spec("daemon.jobs", protocol.ClassRead)) })
		mustPanic(t, func() { NewRegistry().Add(spec(protocol.CommandCatalog, protocol.ClassRead)) })
		mustPanic(t, func() { NewRegistry().Add(spec("x.y", protocol.Class("sometimes"))) })
		notRead := spec("x.y", protocol.ClassSend)
		notRead.Read = true
		mustPanic(t, func() { NewRegistry().Add(notRead) })
	}) {
		return
	}
	r.Add(spec("x.list", protocol.ClassRead,
		protocol.Param{Name: "limit", Kind: protocol.KindInt},
		protocol.Param{Name: "send", Kind: protocol.KindBool, Default: "no"},
		protocol.Param{Name: "order", Kind: protocol.KindString, Choices: []string{"new", "old"}},
		protocol.Param{Name: "after", Kind: protocol.KindDate},
		protocol.Param{Name: "files", Kind: protocol.KindObjects, Fields: []protocol.Param{{Name: "name", Kind: protocol.KindString}}},
		protocol.Param{Name: "id", Kind: protocol.KindID, Required: true}))
	paramAtFault := func(params map[string]string) string {
		_, _, err := r.Resolve("x.list", params)
		var f *Failure
		if !errors.As(err, &f) || f.Code != protocol.CodeResolveFailed {
			return "(not refused)"
		}
		return f.Param
	}
	if !t.Run("an unknown command, an undeclared or a missing param and a bad value are refused naming the param at fault", func(t *testing.T) {
		if _, _, err := r.Resolve("nope", nil); code(err) != protocol.CodeUnknownCommand {
			t.Fatalf("an unknown command: %v", err)
		}
		for want, params := range map[string]map[string]string{
			"folder": {"id": "1", "folder": "f1"}, "id": {},
			"limit": {"id": "1", "limit": "ten"}, "send": {"id": "1", "send": "true"}, "order": {"id": "1", "order": "random"},
		} {
			if got := paramAtFault(params); got != want {
				t.Errorf("%v: refused for %q, want %q", params, got, want)
			}
		}
		for _, bad := range []map[string]string{{"after": "yesterday"}, {"after": "2026-11-27T25:00:00"},
			{"files": "a.txt"}, {"files": `{"name":"a.txt"}`}, {"files": `[{"name":"a.txt"`}} {
			bad["id"] = "1"
			if got := paramAtFault(bad); got == "(not refused)" {
				t.Errorf("%v accepted", bad)
			}
		}
	}) {
		return
	}
	if !t.Run("good values resolve and a default is filled", func(t *testing.T) {
		for _, at := range []string{"2026-11-18", "2026-11-27T10:00:00", "2026-11-27T10:00:00+01:00", "2026-11-27T09:00:00Z"} {
			if _, _, err := r.Resolve("x.list", map[string]string{"id": "1", "after": at}); err != nil {
				t.Errorf("%s refused: %v", at, err)
			}
		}
		_, params, err := r.Resolve("x.list", map[string]string{"id": "1", "limit": "10", "order": "old", "files": ` [{"name":"a.txt"}]`})
		if err != nil || params["send"] != "no" {
			t.Fatalf("got %v %v", params, err)
		}
	}) {
		return
	}
	if !t.Run("a guard stops every command before it prepares or runs, the ones let through run as before", func(t *testing.T) {
		g := NewRegistry()
		prepared := false
		before := spec("t.before", protocol.ClassChange)
		before.Prepare = func(context.Context, Request) (any, error) { prepared = true; return "made", nil }
		g.Add(before)
		g.Guard(func(cmd protocol.Command, req Request) error {
			if cmd.Read || req.Owner {
				return nil
			}
			return Fail("stopped", "no")
		})
		g.Add(spec("t.after", protocol.ClassSend))
		g.Add(spec("t.read", protocol.ClassRead))
		for _, name := range []string{"t.before", "t.after"} {
			s, _, err := g.Resolve(name, nil)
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
		s, _, _ := g.Resolve("t.before", nil)
		if v, err := s.Prepare(context.Background(), Request{Owner: true}); err != nil || v != "made" || !prepared {
			t.Errorf("let through: %v %v", v, err)
		}
		s, _, _ = g.Resolve("t.read", nil)
		if _, err := s.Run(context.Background(), Request{}, nil); err != nil {
			t.Errorf("read: %v", err)
		}
	}) {
		return
	}
	if !t.Run("a cursor comes back under its own prefix only, and other text is no cursor", func(t *testing.T) {
		want := page{Query: "dentist", At: 42}
		text := EncodeCursor("t1.", want)
		var got page
		if !DecodeCursor("t1.", text, &got) || got != want {
			t.Fatalf("%q read as %+v", text, got)
		}
		if DecodeCursor("u1.", text, &got) {
			t.Error("read under another list's prefix")
		}
		for _, other := range []string{"", "t1.", "t1.!!", "t1.bm90IGpzb24", "eyJxIjoiYSJ9", "t1." + strings.Repeat("A", 4*maxCursor)} {
			var none page
			if DecodeCursor("t1.", other, &none) {
				t.Errorf("%.40q read as %+v", other, none)
			}
		}
		decodeCursorSeeds(t, func(text string) { checkDecodeCursor(t, text) })
	}) {
		return
	}
	t.Run("the notifications status says what the daemon has and is never offered to an agent", func(t *testing.T) {
		for _, allowed := range []bool{true, false} {
			s := NotificationsStatus(func() bool { return allowed })
			if !s.NotForAgents {
				t.Fatal("offered to agents")
			}
			got, err := s.Run(context.Background(), Request{}, nil)
			if p, ok := got.Payload.(NotificationsPayload); err != nil || !ok || p.Allowed != allowed {
				t.Fatalf("allowed %v answered %+v, %v", allowed, got.Payload, err)
			}
		}
		got, err := NotificationsStatus(nil).Run(context.Background(), Request{}, nil)
		if p, ok := got.Payload.(NotificationsPayload); err != nil || !ok || p.Allowed {
			t.Fatalf("a daemon that shows none answered %+v, %v", got.Payload, err)
		}
	})
}
