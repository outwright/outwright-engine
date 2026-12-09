// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/protocol"
)

// The folder commands: made, renamed, moved and deleted here at once and on the server through the
// queue, in the order made.

func (f *fixture) folderCmd(name string, params map[string]string) mailcmd.FolderRow {
	f.t.Helper()
	row, _ := answer[mailcmd.FolderRow](f, name, params, "")
	return row
}

func (f *fixture) folderRows() []mailcmd.FolderRow {
	f.t.Helper()
	got, _ := answer[mailcmd.FoldersAnswer](f, "mail.folders", map[string]string{"account": string(f.account.ID)}, "")
	return got.Folders
}

func (f *fixture) serverHas(path string) bool {
	f.t.Helper()
	return slices.ContainsFunc(f.imap.Folders(), func(p string) bool { return p == path })
}

func TestTheFolderCommandsReachTheServer(t *testing.T) {
	f := newFixture(t)
	f.connect()
	account := string(f.account.ID)
	work := f.folderCmd("mail.folder_create", map[string]string{"account": account, "name": "Work"})
	if work.Name != "Work" || work.Path != "Work" || work.Parent != "" {
		t.Fatalf("made %+v", work)
	}
	f.flush()
	year := f.folderCmd("mail.folder_create", map[string]string{"account": account, "name": "2026", "parent": work.ID})
	f.flush()
	if !f.serverHas("Work/2026") {
		t.Fatalf("server %q", f.imap.Folders())
	}
	renamed := f.folderCmd("mail.folder_rename", map[string]string{"id": work.ID, "name": "Jobs"})
	if renamed.ID != work.ID || renamed.Path != "Jobs" {
		t.Fatalf("renamed %+v", renamed)
	}
	f.flush()
	moved := f.folderCmd("mail.folder_move", map[string]string{"id": year.ID})
	if moved.Path != "2026" || moved.Parent != "" {
		t.Fatalf("moved %+v", moved)
	}
	f.flush()
	if !f.serverHas("Jobs") || !f.serverHas("2026") || f.serverHas("Jobs/2026") {
		t.Fatalf("server %q", f.imap.Folders())
	}
	if _, err := f.run("mail.folder_delete", map[string]string{"id": year.ID}, ""); err != nil {
		t.Fatal(err)
	}
	f.flush()
	if f.serverHas("2026") {
		t.Fatalf("server %q", f.imap.Folders())
	}
}

func TestFoldersShowTheTree(t *testing.T) {
	f := newFixture(t)
	f.imap.AddFolder("Work", "")
	f.imap.AddFolder("Work/2026", "")
	f.connect()
	var work, year mailcmd.FolderRow
	for _, r := range f.folderRows() {
		switch r.Path {
		case "Work":
			work = r
		case "Work/2026":
			year = r
		}
	}
	if work.ID == "" || year.ID == "" || year.Parent != work.ID || work.Parent != "" || year.Name != "2026" {
		t.Fatalf("Work %+v, Work/2026 %+v", work, year)
	}
}

func TestANonASCIIFolderIsShownAndMadeOnce(t *testing.T) {
	f := newFixture(t)
	f.connect()
	made := f.folderCmd("mail.folder_create", map[string]string{"account": string(f.account.ID), "name": "Ränta"})
	if made.Name != "Ränta" || made.Path != "Ränta" {
		t.Fatalf("made %+v", made)
	}
	f.flush()
	if !f.serverHas("R&AOQ-nta") {
		t.Fatalf("server %q", f.imap.Folders())
	}
}

func TestTheFolderCommandsRefuseWithCodes(t *testing.T) {
	f := newFixture(t)
	f.connect()
	account := string(f.account.ID)
	inbox := ""
	for _, r := range f.folderRows() {
		if r.Kind == "inbox" {
			inbox = r.ID
		}
	}
	cases := []struct {
		name, command string
		params        map[string]string
		code          string
	}{
		{"a name with the delimiter", "mail.folder_create", map[string]string{"account": account, "name": "a/b"}, mailcmd.CodeInvalidName},
		{"an empty name", "mail.folder_create", map[string]string{"account": account, "name": " "}, mailcmd.CodeInvalidName},
		{"a sibling's name", "mail.folder_create", map[string]string{"account": account, "name": "Archive"}, mailcmd.CodeInvalidName},
		{"the Inbox renamed", "mail.folder_rename", map[string]string{"id": inbox, "name": "In"}, mailcmd.CodeSpecialFolder},
		{"the Inbox deleted", "mail.folder_delete", map[string]string{"id": inbox}, mailcmd.CodeSpecialFolder},
	}
	for _, c := range cases {
		if _, err := f.run(c.command, c.params, ""); code(err) != c.code {
			t.Errorf("%s: %v, want %s", c.name, err, c.code)
		}
	}
	work := f.folderCmd("mail.folder_create", map[string]string{"account": account, "name": "Work"})
	f.flush()
	if _, err := f.run("mail.folder_move", map[string]string{"id": work.ID, "parent": work.ID}, ""); code(err) != mailcmd.CodeInvalidParent {
		t.Errorf("a move under itself: %v", err)
	}
}

// deleteAsk is what mail.folder_delete prepares and asks.
func (f *fixture) deleteAsk(id string) (bool, protocol.Ask) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve("mail.folder_delete", map[string]string{"id": id})
	if err != nil {
		f.t.Fatal(err)
	}
	req := commandRequest(resolved)
	if spec.Prepare == nil || spec.Confirm == nil {
		f.t.Fatal("mail.folder_delete prepares or asks nothing")
	}
	if req.Prepared, err = spec.Prepare(ctx, req); err != nil {
		f.t.Fatal(err)
	}
	forced, _ := req.Prepared.(interface{ MustAsk() bool })
	return forced != nil && forced.MustAsk(), spec.Confirm(req)
}

func TestDeleteAlwaysAsksAndCountsTheSubtree(t *testing.T) {
	f := newFixture(t)
	f.imap.AddFolder("Big", "")
	f.imap.AddFolder("Big/Sub", "")
	for range 3 {
		f.deliverTo("Big", letter{subject: "b"})
	}
	for range 2 {
		f.deliverTo("Big/Sub", letter{subject: "s"})
	}
	f.connect()
	var big string
	for _, r := range f.folderRows() {
		if r.Path == "Big" {
			big = r.ID
		}
	}
	forced, ask := f.deleteAsk(big)
	if !forced {
		t.Fatal("deleting a folder doesn't always ask")
	}
	var report struct {
		Folder   string `json:"folder"`
		Path     string `json:"path"`
		Account  string `json:"account"`
		Messages *int   `json:"messages"`
	}
	if err := json.Unmarshal(ask.Report, &report); err != nil {
		t.Fatal(err)
	}
	if report.Messages == nil || *report.Messages != 5 || report.Folder != "Big" || report.Path != "Big" ||
		report.Account != string(f.account.ID) {
		t.Fatalf("report %s", ask.Report)
	}
}

func TestDeleteOfflineAsksWithoutACount(t *testing.T) {
	f := newFixture(t)
	f.imap.AddFolder("Big", "")
	f.connect()
	var big string
	for _, r := range f.folderRows() {
		if r.Path == "Big" {
			big = r.ID
		}
	}
	f.imap.Stop()
	forced, ask := f.deleteAsk(big)
	var report struct {
		Messages *int `json:"messages"`
	}
	if err := json.Unmarshal(ask.Report, &report); err != nil {
		t.Fatal(err)
	}
	if !forced || report.Messages != nil {
		t.Fatalf("forced %v, report %s", forced, ask.Report)
	}
}

func commandRequest(resolved map[string]string) commands.Request {
	return commands.Request{Params: resolved, Account: resolved["account"]}
}

// The owner's yes is to the folder as they were asked about it: one that gained a subfolder or
// mail meanwhile is not deleted, and the command says so (folder_changed).
func TestADeleteIsOfWhatTheOwnerWasAskedAbout(t *testing.T) {
	f := newFixture(t)
	f.imap.AddFolder("Tmp", "")
	f.imap.AddFolder("Taxes", "")
	f.connect()
	var tmp, taxes string
	for _, r := range f.folderRows() {
		switch r.Path {
		case "Tmp":
			tmp = r.ID
		case "Taxes":
			taxes = r.ID
		}
	}
	spec, resolved, err := f.registry.Resolve("mail.folder_delete", map[string]string{"id": tmp})
	if err != nil {
		t.Fatal(err)
	}
	req := commandRequest(resolved)
	if req.Prepared, err = spec.Prepare(ctx, req); err != nil {
		t.Fatal(err)
	}
	// While the owner is asked, another folder goes under it.
	f.folderCmd("mail.folder_move", map[string]string{"id": taxes, "parent": tmp})
	f.flush()
	if _, err := spec.Run(ctx, req, nobody{}); code(err) != mailcmd.CodeFolderChanged {
		t.Fatalf("run: %v, want %s", err, mailcmd.CodeFolderChanged)
	}
	if !f.serverHas("Tmp") || !f.serverHas("Tmp/Taxes") {
		t.Fatalf("server %q", f.imap.Folders())
	}
}

// mail.folder_changes says which accounts have a folder change waiting and which changes were
// refused; mail.folder_refusal_dismiss takes a refusal away once the owner has seen it.
func TestFolderChangesSayWhatWaitsAndWhatWasRefused(t *testing.T) {
	f := newFixture(t)
	f.connect()
	account := string(f.account.ID)
	changes := func() mailcmd.FolderChangesAnswer {
		t.Helper()
		got, _ := answer[mailcmd.FolderChangesAnswer](f, "mail.folder_changes", nil, "")
		return got
	}
	if got := changes(); len(got.Waiting) != 0 || len(got.Refused) != 0 {
		t.Fatalf("at first %+v", got)
	}
	f.folderCmd("mail.folder_create", map[string]string{"account": account, "name": "Work"})
	if got := changes(); !slices.Equal(got.Waiting, []string{account}) {
		t.Fatalf("waiting %+v", got)
	}
	f.flush()
	f.imap.Refuse("CREATE", "Box", "NO", 0)
	f.folderCmd("mail.folder_create", map[string]string{"account": account, "name": "Box"})
	_ = f.env.Coordinator.Queue().Run(ctx, f.account.ID)
	got := changes()
	if len(got.Waiting) != 0 || len(got.Refused) != 1 {
		t.Fatalf("after the refusal %+v", got)
	}
	refused := got.Refused[0]
	if refused.ID == "" || refused.Account != account || refused.Name != "Box" || refused.GaveUp {
		t.Fatalf("refused %+v", refused)
	}
	one, _ := answer[mailcmd.FolderChangesAnswer](f, "mail.folder_changes", map[string]string{"account": "someone-else"}, "")
	if len(one.Refused) != 0 || len(one.Waiting) != 0 {
		t.Fatalf("another account's %+v", one)
	}
	if _, err := f.run("mail.folder_refusal_dismiss", map[string]string{"id": refused.ID}, ""); err != nil {
		t.Fatal(err)
	}
	if got := changes(); len(got.Refused) != 0 {
		t.Fatalf("after the dismissal %+v", got)
	}
	if _, err := f.run("mail.folder_refusal_dismiss", map[string]string{"id": refused.ID}, ""); code(err) != protocol.CodeNotFound {
		t.Fatalf("dismissed twice: %v", err)
	}
	if _, err := f.run("mail.folder_refusal_dismiss", map[string]string{"id": "f3"}, ""); code(err) != protocol.CodeResolveFailed {
		t.Fatalf("a folder's id: %v", err)
	}
}

// #44: a folder change while another of the account still waits for the server queues behind it:
// a folder made, then one under it, at once, are both on the server once the queue has run; a
// rename and a delete queued behind them follow in order.
func TestFolderChangesFollowOneAnother(t *testing.T) {
	f := newFixture(t)
	f.connect()
	account := string(f.account.ID)
	work := f.folderCmd("mail.folder_create", map[string]string{"account": account, "name": "Work"})
	year := f.folderCmd("mail.folder_create", map[string]string{"account": account, "name": "2026", "parent": work.ID})
	if year.Path != "Work/2026" || year.Parent != work.ID {
		t.Fatalf("made %+v", year)
	}
	f.flush()
	if !f.serverHas("Work") || !f.serverHas("Work/2026") {
		t.Fatalf("server %q", f.imap.Folders())
	}
	home := f.folderCmd("mail.folder_create", map[string]string{"account": account, "name": "Home"})
	f.folderCmd("mail.folder_rename", map[string]string{"id": home.ID, "name": "House"})
	f.folderCmd("mail.folder_move", map[string]string{"id": year.ID, "parent": home.ID})
	f.flush()
	for _, path := range []string{"House", "House/2026", "Work"} {
		if !f.serverHas(path) {
			t.Errorf("the server has no %s: %q", path, f.imap.Folders())
		}
	}
	if f.serverHas("Home") || f.serverHas("Work/2026") {
		t.Errorf("server %q", f.imap.Folders())
	}
	if changes, _ := answer[mailcmd.FolderChangesAnswer](f, "mail.folder_changes", nil, ""); len(changes.Waiting) != 0 || len(changes.Refused) != 0 {
		t.Errorf("changes %+v", changes)
	}
}
