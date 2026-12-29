// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"
	"time"
)

// TestAnActionRoundTripsThroughJSON: the queue stores actions as JSON, every kind of them.
func TestAnActionRoundTripsThroughJSON(t *testing.T) {
	actions := []Action{
		SetRead(1, true), SetRead(2, false), SetFlagged(3, true), Move(4, FolderTrash), MoveTo(5, 42),
		Delete(6), Send(7), SaveDraft(8), FileSent(9), CreateFolder(10), RenameFolder(11, "Work", "Jobs"),
		DeleteFolder(12, []FolderPath{{ID: 12, Path: "Work"}}),
	}
	kinds := map[ActionKind]bool{}
	for _, a := range actions {
		kinds[a.Kind] = true
		b, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		back, err := DecodeAction(b)
		if err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if !reflect.DeepEqual(back, a) {
			t.Fatalf("got %+v, want %+v", back, a)
		}
	}
	if len(kinds) != len(actionKinds) {
		t.Fatalf("%d kinds covered of %d", len(kinds), len(actionKinds))
	}
}

func TestAnActionNamesItsMessage(t *testing.T) {
	for _, a := range []Action{SetRead(7, true), Move(7, FolderInbox), MoveTo(7, 1), Delete(7), Send(7), SaveDraft(7), FileSent(7)} {
		if a.Target() != 7 {
			t.Fatalf("%+v: target %d", a, a.Target())
		}
	}
}

// TestAStoredActionThatMakesNoSenseIsAnError: stored data is checked, never trusted.
func TestAStoredActionThatMakesNoSenseIsAnError(t *testing.T) {
	for _, raw := range []string{
		`{}`, `{"kind":"explode","message":1}`, `{"kind":"move","message":1,"toKind":"attic"}`,
		`{"kind":"move","message":1}`, `{"kind":"moveTo","message":1}`, `{"kind":"delete","message":0}`,
		`not json`, `{"kind":"delete","message":-3}`,
	} {
		if a, err := DecodeAction([]byte(raw)); err == nil {
			t.Errorf("%s decoded as %+v", raw, a)
		}
	}
}

func TestOnlyKnownSendRefusalsAreValid(t *testing.T) {
	for _, r := range []SendRefusal{RecipientRefused, MessageRefused, InvalidRecipient, AddressNeedsSMTPUTF8, ProtectionUnavailable, ProtectionKeyMissing} {
		if !r.Valid() {
			t.Fatalf("%q is not valid", r)
		}
	}
	if SendRefusal("nope").Valid() || SendRefusal("").Valid() {
		t.Fatal("a made-up refusal is valid")
	}
}

// A folder change is about a folder, not a message: valid with its folder and what it needs (a
// rename its two paths, a delete the folders it takes), and never a message's change.
func TestAFolderChangeIsAboutItsFolder(t *testing.T) {
	create := CreateFolder(5)
	rename := RenameFolder(5, "Work", "Jobs")
	remove := DeleteFolder(5, []FolderPath{{ID: 6, Path: "Work/2026"}, {ID: 5, Path: "Work"}})
	for _, a := range []Action{create, rename, remove} {
		if err := a.Validate(); err != nil {
			t.Errorf("%s: %v", a.Kind, err)
		}
		if !a.IsFolderChange() || a.Target() != 0 {
			t.Errorf("%s: folder change %v, target %d", a.Kind, a.IsFolderChange(), a.Target())
		}
		b, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		if back, err := DecodeAction(b); err != nil || !reflect.DeepEqual(back, a) {
			t.Errorf("%s: read back %+v %v", a.Kind, back, err)
		}
	}
	for _, bad := range []Action{
		{Kind: ActionCreateFolder},
		{Kind: ActionRenameFolder, Folder: 5, From: "Work"},
		{Kind: ActionDeleteFolder, Folder: 5},
	} {
		if bad.Validate() == nil {
			t.Errorf("%+v is valid", bad)
		}
	}
	if SetRead(3, true).IsFolderChange() {
		t.Error("a message's change is a folder change")
	}
}

// TestAMoveCarriesAReport: a move may carry a junk, phishing or not-junk report, nothing else may,
// and an action stored before reports existed still reads.
func TestAMoveCarriesAReport(t *testing.T) {
	for _, r := range []Report{ReportJunk, ReportPhishing, ReportNotJunk} {
		for _, a := range []Action{MoveReported(1, FolderJunk, r), {Kind: ActionMoveTo, Message: 1, ToFolder: 3, Report: r}} {
			if err := a.Validate(); err != nil {
				t.Fatalf("%+v: %v", a, err)
			}
			b, err := json.Marshal(a)
			if err != nil {
				t.Fatal(err)
			}
			if back, err := DecodeAction(b); err != nil || back.Report != r {
				t.Fatalf("%s: %+v %v", b, back, err)
			}
		}
	}
	for _, a := range []Action{
		{Kind: ActionMove, Message: 1, ToKind: FolderJunk, Report: "spam"},
		{Kind: ActionSetRead, Message: 1, Report: ReportJunk},
		{Kind: ActionDelete, Message: 1, Report: ReportJunk},
	} {
		if err := a.Validate(); err == nil {
			t.Errorf("%+v is valid", a)
		}
	}
	old, err := DecodeAction([]byte(`{"kind":"move","message":1,"toKind":"junk"}`))
	if err != nil || old.Report != "" {
		t.Fatalf("%+v %v", old, err)
	}
}

// A send is held until its time, and never by a time further ahead than MaxHold.
func TestHeldAt(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cases := []struct {
		name string
		a    Action
		want bool
	}{
		{"not a send", Action{Kind: ActionSetRead, Message: 1, HoldUntil: now.Unix() + 10}, false},
		{"held", Action{Kind: ActionSend, Message: 1, HoldUntil: now.Unix() + 10}, true},
		{"due", Action{Kind: ActionSend, Message: 1, HoldUntil: now.Unix()}, false},
		{"no hold", Action{Kind: ActionSend, Message: 1}, false},
		{"too far ahead", Action{Kind: ActionSend, Message: 1, HoldUntil: now.Unix() + 61}, false},
		{"at the limit", Action{Kind: ActionSend, Message: 1, HoldUntil: now.Unix() + 60}, true},
		{"overflowing", Action{Kind: ActionSend, Message: 1, HoldUntil: math.MaxInt64}, false},
	}
	for _, c := range cases {
		if got := c.a.HeldAt(now); got != c.want {
			t.Errorf("%s: held %v, want %v", c.name, got, c.want)
		}
	}
	if (Action{Kind: ActionSend, Message: 1, HoldUntil: math.MinInt64}).HeldAt(time.Unix(math.MaxInt64/2, 0)) {
		t.Error("a time far behind holds")
	}
}
