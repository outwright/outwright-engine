// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// The steps of TestChangingMail that are about folders, the owner's sorting of senders and the
// commands around a message (focus, block, report, unsubscribe, notices); they run on its fixture.

func (f *fixture) folderByPath(path string) mailcmd.FolderRow {
	f.t.Helper()
	for _, r := range f.folderRows() {
		if r.Path == path {
			return r
		}
	}
	f.t.Fatalf("no folder at %q in %+v", path, f.folderRows())
	return mailcmd.FolderRow{}
}

// deleteAsk is what mail.folder_delete prepares and asks, and the request it ran.
func (f *fixture) deleteAsk(id string) (bool, protocol.Ask, commands.Spec, commands.Request) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve("mail.folder_delete", map[string]string{"id": id})
	if err != nil {
		f.t.Fatal(err)
	}
	req := commands.Request{Params: resolved, Account: resolved["account"]}
	if spec.Prepare == nil || spec.Confirm == nil {
		f.t.Fatal("mail.folder_delete prepares or asks nothing")
	}
	if req.Prepared, err = spec.Prepare(ctx, req); err != nil {
		f.t.Fatal(err)
	}
	forced, _ := req.Prepared.(interface{ MustAsk() bool })
	return forced != nil && forced.MustAsk(), spec.Confirm(req), spec, req
}

// foldersStep: made, renamed, moved and deleted here at once and on the server in the order made,
// a tree shown, a non-ASCII name made once, refusals with codes, what waits and what was refused.
func (f *fixture) foldersStep(t *testing.T) {
	account := string(f.account.ID)
	leaf := f.folderByPath("Tree/Leaf")
	if tree := f.folderByPath("Tree"); leaf.Parent != tree.ID || tree.Parent != "" || leaf.Name != "Leaf" {
		t.Fatalf("the tree: %+v under %+v", leaf, tree)
	}
	work := f.folderCmd("mail.folder_create", map[string]string{"account": account, "name": "Work"})
	if work.Name != "Work" || work.Path != "Work" || work.Parent != "" {
		t.Fatalf("made %+v", work)
	}
	year := f.folderCmd("mail.folder_create", map[string]string{"account": account, "name": "2026", "parent": work.ID})
	if year.Path != "Work/2026" || year.Parent != work.ID {
		t.Fatalf("made %+v", year)
	}
	if changes, _ := answer[mailcmd.FolderChangesAnswer](f, "mail.folder_changes", nil, ""); !slices.Equal(changes.Waiting, []string{account}) {
		t.Fatalf("waiting %+v", changes)
	}
	f.flush()
	if !f.serverHas("Work") || !f.serverHas("Work/2026") {
		t.Fatalf("server %q", f.imap.Folders())
	}
	home := f.folderCmd("mail.folder_create", map[string]string{"account": account, "name": "Home"})
	f.folderCmd("mail.folder_rename", map[string]string{"id": home.ID, "name": "House"})
	if renamed := f.folderCmd("mail.folder_rename", map[string]string{"id": work.ID, "name": "Jobs"}); renamed.ID != work.ID || renamed.Path != "Jobs" {
		t.Fatalf("renamed %+v", renamed)
	}
	if moved := f.folderCmd("mail.folder_move", map[string]string{"id": year.ID, "parent": home.ID}); moved.Path != "House/2026" {
		t.Fatalf("moved %+v", moved)
	}
	f.flush()
	for _, path := range []string{"House", "House/2026", "Jobs"} {
		if !f.serverHas(path) {
			t.Errorf("the server has no %s: %q", path, f.imap.Folders())
		}
	}
	if f.serverHas("Home") || f.serverHas("Work") || f.serverHas("Work/2026") {
		t.Errorf("server %q", f.imap.Folders())
	}
	if top := f.folderCmd("mail.folder_move", map[string]string{"id": year.ID}); top.Path != "2026" || top.Parent != "" {
		t.Fatalf("moved to the top %+v", top)
	}
	if _, err := f.run("mail.folder_delete", map[string]string{"id": year.ID}, ""); err != nil {
		t.Fatal(err)
	}
	f.flush()
	if !f.serverHas("House") || f.serverHas("2026") || f.serverHas("House/2026") {
		t.Fatalf("server %q", f.imap.Folders())
	}
	if made := f.folderCmd("mail.folder_create", map[string]string{"account": account, "name": "Ränta"}); made.Name != "Ränta" || made.Path != "Ränta" {
		t.Fatalf("made %+v", made)
	}
	f.flush()
	if !f.serverHas("R&AOQ-nta") {
		t.Fatalf("server %q", f.imap.Folders())
	}

	inbox := f.inboxID()
	for _, c := range []struct {
		name, command string
		params        map[string]string
		code          string
	}{
		{"a name with the delimiter", "mail.folder_create", map[string]string{"account": account, "name": "a/b"}, mailcmd.CodeInvalidName},
		{"an empty name", "mail.folder_create", map[string]string{"account": account, "name": " "}, mailcmd.CodeInvalidName},
		{"a sibling's name", "mail.folder_create", map[string]string{"account": account, "name": "Archive"}, mailcmd.CodeInvalidName},
		{"the Inbox renamed", "mail.folder_rename", map[string]string{"id": inbox, "name": "In"}, mailcmd.CodeSpecialFolder},
		{"the Inbox deleted", "mail.folder_delete", map[string]string{"id": inbox}, mailcmd.CodeSpecialFolder},
		{"a move under itself", "mail.folder_move", map[string]string{"id": home.ID, "parent": home.ID}, mailcmd.CodeInvalidParent},
	} {
		if _, err := f.run(c.command, c.params, ""); code(err) != c.code {
			t.Errorf("%s: %v, want %s", c.name, err, c.code)
		}
	}

	if err := f.env.Accounts.Store.SetAccountOff(ctx, f.account.ID, true); err != nil {
		t.Fatal(err)
	}
	all, _ := answer[mailcmd.FoldersAnswer](f, "mail.folders", nil, "")
	if slices.ContainsFunc(all.Folders, func(r mailcmd.FolderRow) bool { return r.Account == account }) {
		t.Errorf("folders of an account turned off: %+v", all.Folders)
	}
	if err := f.env.Accounts.Store.SetAccountOff(ctx, f.account.ID, false); err != nil {
		t.Fatal(err)
	}
}

// folderDeleteStep: a delete always asks, counts the subtree, and is of what the owner was asked
// about.
func (f *fixture) folderDeleteStep(t *testing.T) {
	forced, ask, _, _ := f.deleteAsk(f.folderByPath("Big").ID)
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
	if report.Messages == nil || *report.Messages != 5 || report.Folder != "Big" || report.Path != "Big" || report.Account != string(f.account.ID) {
		t.Fatalf("report %s", ask.Report)
	}
	// While the owner is asked about Tmp, another folder goes under it.
	_, _, spec, req := f.deleteAsk(f.folderByPath("Tmp").ID)
	f.folderCmd("mail.folder_move", map[string]string{"id": f.folderByPath("Taxes").ID, "parent": f.folderByPath("Tmp").ID})
	f.flush()
	if _, err := spec.Run(ctx, req, nobody{}); code(err) != mailcmd.CodeFolderChanged {
		t.Fatalf("run: %v, want %s", err, mailcmd.CodeFolderChanged)
	}
	if !f.serverHas("Tmp") || !f.serverHas("Tmp/Taxes") {
		t.Fatalf("server %q", f.imap.Folders())
	}
}

// folderSyncStep: mode and alerts set and read back, the Inbox always synced and told, a sync that
// changes nothing refused, push told of alerts, no more than ten alerting folders.
func (f *fixture) folderSyncStep(t *testing.T, push *tellings) {
	inbox := f.inboxID()
	sent := f.env.Folder(t, f.account.ID, model.FolderSent).ID.Wire()
	for _, r := range f.folderRows() {
		if r.ID == inbox && (r.Sync != "kept" || !r.Alerts) {
			t.Errorf("the Inbox by default: %+v", r)
		}
	}
	if row := f.folderCmd("mail.folder_sync", map[string]string{"folder": sent, "mode": "none", "alerts": "yes"}); row.Sync != "none" || !row.Alerts || row.ID != sent {
		t.Fatalf("the folder set: %+v", row)
	}
	for _, r := range f.folderRows() {
		if r.ID == sent && (r.Sync != "none" || !r.Alerts) {
			t.Errorf("mail.folders says %+v", r)
		}
	}
	f.folderCmd("mail.folder_sync", map[string]string{"folder": sent, "alerts": "no", "mode": "kept"})
	for _, c := range []struct {
		params map[string]string
		code   string
	}{
		{map[string]string{"folder": sent, "mode": "sometimes"}, protocol.CodeResolveFailed},
		{map[string]string{"folder": "f999", "mode": "kept"}, protocol.CodeNotFound},
		{map[string]string{"folder": sent}, protocol.CodeInvalidInput},
		{map[string]string{"folder": inbox, "mode": "none"}, mailcmd.CodeSpecialFolder},
		{map[string]string{"folder": inbox, "mode": "on_open"}, mailcmd.CodeSpecialFolder},
		{map[string]string{"folder": inbox, "alerts": "no"}, mailcmd.CodeSpecialFolder},
	} {
		if _, err := f.run("mail.folder_sync", c.params, ""); code(err) != c.code {
			t.Errorf("%v: %v, want %s", c.params, err, c.code)
		}
	}
	if row := f.folderCmd("mail.folder_sync", map[string]string{"folder": inbox, "mode": "kept", "alerts": "yes"}); row.Sync != "kept" || !row.Alerts {
		t.Errorf("the Inbox set as it is: %+v", row)
	}
	if _, err := f.run("mail.list", map[string]string{"folder": inbox}, ""); err != nil {
		t.Fatal(err)
	}
	if shown, ok := f.env.Coordinator.ShownFolder(f.account.ID); !ok || shown.Wire() != inbox {
		t.Errorf("the folder on screen: %v, %v", shown, ok)
	}

	// Push is told when alerts change, or when the mode of an alerting folder stops syncing it, and
	// when a folder is renamed while any alerts.
	before := push.count()
	delta := func(step string, want int) {
		t.Helper()
		if got := push.count() - before; got != want {
			t.Fatalf("%s: push told %d times, want %d", step, got, want)
		}
	}
	account := string(f.account.ID)
	lists := f.folderCmd("mail.folder_create", map[string]string{"account": account, "name": "Lists"}).ID
	pushy := f.folderCmd("mail.folder_create", map[string]string{"account": account, "name": "Pushy"}).ID
	f.flush()
	before = push.count()
	f.folderCmd("mail.folder_rename", map[string]string{"id": lists, "name": "Listor"})
	delta("a rename with no folder alerting", 0)
	f.folderCmd("mail.folder_sync", map[string]string{"folder": pushy, "mode": "kept"})
	delta("a mode alone", 0)
	f.folderCmd("mail.folder_sync", map[string]string{"folder": pushy, "alerts": "yes"})
	delta("alerts on", 1)
	if push.told[before] != f.account.ID {
		t.Errorf("push told of %v", push.told[before:])
	}
	f.folderCmd("mail.folder_rename", map[string]string{"id": pushy, "name": "Pushed"})
	delta("a rename while one alerts", 2)
	f.folderCmd("mail.folder_sync", map[string]string{"folder": pushy, "mode": "none"})
	delta("an alerting folder no longer synced", 3)
	f.folderCmd("mail.folder_sync", map[string]string{"folder": pushy, "alerts": "no", "mode": "kept"})
	f.flush()

	var ruled []string
	for _, r := range f.folderRows() {
		if strings.HasPrefix(r.Path, "Rules/") {
			ruled = append(ruled, r.ID)
		}
	}
	if len(ruled) != 11 {
		t.Fatalf("%d ruled folders, want 11", len(ruled))
	}
	for _, id := range ruled[:10] {
		f.folderCmd("mail.folder_sync", map[string]string{"folder": id, "alerts": "yes"})
	}
	if _, err := f.run("mail.folder_sync", map[string]string{"folder": ruled[10], "alerts": "yes"}, ""); code(err) != "too_many_alerts" {
		t.Fatalf("the eleventh alerting folder: %v", err)
	}
	for _, r := range f.folderRows() {
		if r.ID == ruled[10] && r.Alerts {
			t.Errorf("the refused folder alerts: %+v", r)
		}
	}
	for _, id := range ruled[:10] {
		f.folderCmd("mail.folder_sync", map[string]string{"folder": id, "alerts": "no"})
	}
}

// focusStep: moving a sender to Other sorts their mail there, the mail here with it, and tells the
// lists; new mail follows; a focus names a message or a sender, exactly one.
func (f *fixture) focusStep(t *testing.T, events *told) {
	inbox := f.env.Folder(t, f.account.ID, model.FolderInbox).ID
	// Other holds Kim's mail, and the list mail the engine sorts there itself.
	other := func() string {
		var kim []string
		for _, r := range f.list(map[string]string{"focus": "other"}).Messages {
			if strings.HasPrefix(r.Subject, "Kim") {
				kim = append(kim, r.Subject)
			}
		}
		return strings.Join(kim, ",")
	}
	before := events.changedIn(inbox)
	a, _ := answer[mailcmd.FocusAnswer](f, "mail.focus", map[string]string{"message": f.idOf("Kim two"), "to": "other"}, "")
	if a.Moved != 2 {
		t.Errorf("moved %d", a.Moved)
	}
	if got := other(); got != "Kim two,Kim one" {
		t.Errorf("Other lists %q", got)
	}
	if n := events.changedIn(inbox) - before; n != 2 {
		t.Errorf("told %d changed", n)
	}
	f.deliver(letter{subject: "Kim three", from: "kim@example.org"})
	f.env.Sync(t)
	if got := other(); got != "Kim three,Kim two,Kim one" {
		t.Errorf("new mail from the sender lists %q in Other", got)
	}
	if _, err := f.run("mail.focus", map[string]string{"sender": "kim@example.org", "to": "focused"}, ""); err != nil {
		t.Fatal(err)
	}
	if got := other(); got != "" {
		t.Errorf("back to Focused, Other lists %q", got)
	}
	for _, params := range []map[string]string{{"to": "other"}, {"message": f.idOf("Kim one"), "sender": "kim@example.org", "to": "other"}} {
		if _, err := f.run("mail.focus", params, ""); code(err) != protocol.CodeResolveFailed {
			t.Errorf("%v: %v", params, err)
		}
	}
	if _, err := f.run("mail.focus", map[string]string{"message": "m999", "to": "other"}, ""); code(err) != protocol.CodeNotFound {
		t.Errorf("a message no one has: %v", err)
	}
}

// blocksStep: blocking a sender's mail sends it to Junk as junk, a hostile From is refused,
// unblocking is the owner's alone, the list says when, and a full list refuses one more.
func (f *fixture) blocksStep(t *testing.T) {
	one, two, hostile := f.idOf("Block one"), f.idOf("Block two"), f.idOf("Hostile")
	before := time.Now().Add(-time.Minute)
	got := f.change("mail.block", []string{one, two, hostile}, nil)
	if len(got) != 3 {
		t.Fatalf("outcomes %+v", got)
	}
	allOK(t, got[:2], []string{one, two})
	if got[2].ID != hostile || got[2].Outcome != mailcmd.OutcomeFailed || got[2].Code != mailcmd.CodeNoSender {
		t.Errorf("hostile: %+v", got[2])
	}
	blocked := func() []mailcmd.BlockedSenderRow {
		a, _ := answer[mailcmd.BlockedAnswer](f, "mail.blocked", nil, "")
		return a.Senders
	}
	rows := blocked()
	if len(rows) != 1 || rows[0].Address != "a@example.org" || rows[0].Account != string(f.account.ID) || rows[0].BlockedAt.Before(before) {
		t.Fatalf("blocked %+v", rows)
	}
	f.flush()
	junk := f.subjectsOn("Junk")
	for _, s := range []string{"Block one", "Block two"} {
		if !slices.Contains(junk, s) || !slices.Contains(f.flagsOf("Junk", s), "$Junk") {
			t.Errorf("%s: Junk holds %q, flags %v", s, junk, f.flagsOf("Junk", s))
		}
	}
	if inbox := f.subjectsOn("INBOX"); !slices.Contains(inbox, "Hostile") || slices.Contains(inbox, "Block one") {
		t.Errorf("the Inbox holds %q", inbox)
	}
	f.change("mail.block", []string{f.idOf("Block three")}, nil)
	spec, _, err := f.registry.Resolve("mail.unblock", map[string]string{"account": string(f.account.ID), "address": "a@example.org"})
	if err != nil || !spec.NotForAgents {
		t.Fatalf("spec %+v, err %v", spec.Command, err)
	}
	if _, err := f.runOwners("mail.unblock", map[string]string{"account": string(f.account.ID), "address": "A@example.org"}); err != nil {
		t.Fatal(err)
	}
	if rows := blocked(); len(rows) != 1 || rows[0].Address != "b@example.org" {
		t.Errorf("blocked %+v", rows)
	}
	// Filled until the store takes no more (the commands may not name the store's bound).
	full := false
	for i := 0; i < 10000 && !full; i++ {
		full = f.env.Accounts.Store.BlockSender(ctx, string(f.account.ID), fmt.Sprintf("s%d@example.org", i), time.Now()) != nil
	}
	if !full {
		t.Fatal("the list never filled")
	}
	if got := f.change("mail.block", []string{f.idOf("Block four")}, nil); len(got) != 1 || got[0].Outcome != mailcmd.OutcomeFailed || got[0].Code != mailcmd.CodeBlockListFull {
		t.Errorf("full: %+v", got)
	}
}

// reportStep: junk, phishing and not junk reach the server with their keywords, a mail already in
// Junk reported phishing stays, not junk takes only a mail in Junk to the Inbox, and the two kinds
// together are refused.
func (f *fixture) reportStep(t *testing.T) {
	junk, phish, both := f.idOf("Junk me"), f.idOf("Phish me"), f.idOf("Phish me too")
	allOK(t, f.change("mail.report", []string{junk, both}, nil), []string{junk, both})
	f.flush()
	allOK(t, f.change("mail.report", []string{both, phish}, map[string]string{"phishing": protocol.BoolYes}), []string{both, phish})
	f.flush()
	for subject, want := range map[string][]string{"Junk me": {"$Junk"}, "Phish me": {"$Junk", "$Phishing"}, "Phish me too": {"$Junk", "$Phishing"}} {
		if got := f.flagsOf("Junk", subject); !containsAll(got, want) {
			t.Errorf("%s: %v", subject, got)
		}
	}
	allOK(t, f.change("mail.report", []string{junk}, map[string]string{"notJunk": protocol.BoolYes}), []string{junk})
	f.flush()
	if got := f.flagsOf("INBOX", "Junk me"); !slices.Contains(got, "$NotJunk") || slices.Contains(got, "$Junk") {
		t.Errorf("not junk: %v", got)
	}
	archived, junked, filed := f.idOf("Archived"), f.idOf("In Junk"), f.idOf("Filed")
	all := []string{archived, junked, filed}
	allOK(t, f.change("mail.report", all, map[string]string{"notJunk": "yes"}), all)
	f.flush()
	if got := f.subjectsOn("Archive"); !slices.Contains(got, "Archived") {
		t.Errorf("Archive holds %q: the archived mail moved", got)
	}
	if got := f.subjectsOn("INBOX"); !slices.Contains(got, "In Junk") {
		t.Errorf("Inbox holds %q", got)
	}
	if flags := f.flagsOf("Archive", "Archived"); slices.Contains(flags, "$Phishing") || !slices.Contains(flags, "$NotJunk") {
		t.Errorf("archived flags %q", flags)
	}
	if flags := f.flagsOf("Projects", "Filed"); slices.Contains(flags, "$Phishing") {
		t.Errorf("filed flags %q", flags)
	}
	if _, err := f.run("mail.report", map[string]string{"ids": junk, "phishing": protocol.BoolYes, "notJunk": protocol.BoolYes}, ""); code(err) != protocol.CodeResolveFailed {
		t.Errorf("both: %v", err)
	}
}

// unsubscribeStep: the question names the list and, for the mail kind, who the message goes to and
// from; the run sends it and answers the list as left; a page is refused.
func (f *fixture) unsubscribeStep(t *testing.T) {
	spec, ok := f.registry.Lookup("mail.unsubscribe")
	if !ok || spec.Confirm == nil || spec.Class != protocol.ClassSend {
		t.Fatal("mail.unsubscribe asks nothing, or is no send")
	}
	id := f.idOf("List mail")
	var report mailcmd.UnsubscribeReport
	ask := spec.Confirm(commands.Request{Params: map[string]string{"id": id}})
	if err := json.Unmarshal(ask.Report, &report); err != nil ||
		report != (mailcmd.UnsubscribeReport{List: "Weekly News", Kind: "mail", To: "leave@example.org", From: "jk@example.org"}) {
		t.Fatalf("report %s: %v", ask.Report, err)
	}
	if accounts, err := spec.Accounts(ctx, commands.Request{Params: map[string]string{"id": id}}); err != nil || len(accounts) != 1 {
		t.Fatalf("accounts %v %v", accounts, err)
	}
	got, res := answer[mailcmd.Unsubscribe](f, "mail.unsubscribe", map[string]string{"id": id}, "")
	if got.Kind != "mail" || !got.Done || got.List != "Weekly News" {
		t.Fatalf("answer %+v", got)
	}
	f.flush()
	if sent := f.smtp.Received(); len(sent) == 0 || !slices.Equal(sent[len(sent)-1].To, []string{"leave@example.org"}) ||
		!strings.Contains(string(sent[len(sent)-1].Data), "From: ") || !strings.Contains(string(sent[len(sent)-1].Data), "jk@example.org") {
		t.Fatalf("the unsubscribe message did not reach the list's address from the account: %+v", sent)
	}
	// The list's name is the sender's: it stays in the payload, which an agent reads framed.
	if strings.Contains(res.Answer, "Weekly") {
		t.Fatalf("the answer's words carry the sender's text: %q", res.Answer)
	}
	if _, err := f.run("mail.unsubscribe", map[string]string{"id": f.idOf("List page")}, ""); err == nil {
		t.Fatal("a page was left by the engine")
	}
}

// noticesStep: turning notifications on announces nothing already in the Inbox, what comes after
// is answered once with who sent it, nothing with them off, and the command is the app's alone.
func (f *fixture) noticesStep(t *testing.T) {
	notices := func() mailcmd.NoticesAnswer {
		got, _ := answer[mailcmd.NoticesAnswer](f, "mail.new_notices", nil, "")
		return got
	}
	setNotifies := func(on bool) {
		if err := f.env.Accounts.Store.SetNotifies(ctx, f.account.ID, on); err != nil {
			t.Fatal(err)
		}
	}
	setNotifies(true)
	if got := notices(); len(got.Notices) != 0 {
		t.Fatalf("announced what was there: %+v", got)
	}
	f.deliver(letter{subject: "new one", from: "Bo Ek <bo@example.org>", at: time.Now()})
	f.env.Sync(t)
	got := notices()
	if len(got.Notices) != 1 || got.Notices[0].Subject != "new one" || got.Notices[0].From.Name != "Bo Ek" ||
		got.Notices[0].Account != string(f.account.ID) || got.Notices[0].Message == "" {
		t.Fatalf("notices %+v", got)
	}
	if again := notices(); len(again.Notices) != 0 {
		t.Fatalf("answered twice: %+v", again)
	}
	setNotifies(false)
	f.deliver(letter{subject: "quiet", at: time.Now()})
	f.env.Sync(t)
	if got := notices(); len(got.Notices) != 0 {
		t.Fatalf("notices with notifications off: %+v", got)
	}
	if spec, _, err := f.registry.Resolve("mail.new_notices", nil); err != nil || !spec.NotForAgents {
		t.Fatalf("spec %+v, err %v", spec.Command, err)
	}
}

// folderRefusalStep: a folder change the server refuses is told, per account, until the owner
// dismisses it. It runs last: the refused folder stays here, which a later sync would trip on.
func (f *fixture) folderRefusalStep(t *testing.T) {
	account := string(f.account.ID)
	f.imap.Refuse("CREATE", "Box", "NO", 0)
	f.folderCmd("mail.folder_create", map[string]string{"account": account, "name": "Box"})
	f.flush()
	changes, _ := answer[mailcmd.FolderChangesAnswer](f, "mail.folder_changes", nil, "")
	if len(changes.Waiting) != 0 || len(changes.Refused) != 1 {
		t.Fatalf("after the refusal %+v", changes)
	}
	refused := changes.Refused[0]
	if refused.ID == "" || refused.Account != account || refused.Name != "Box" || refused.GaveUp {
		t.Fatalf("refused %+v", refused)
	}
	if one, _ := answer[mailcmd.FolderChangesAnswer](f, "mail.folder_changes", map[string]string{"account": "someone-else"}, ""); len(one.Refused) != 0 || len(one.Waiting) != 0 {
		t.Fatalf("another account's %+v", one)
	}
	if _, err := f.run("mail.folder_refusal_dismiss", map[string]string{"id": refused.ID}, ""); err != nil {
		t.Fatal(err)
	}
	if again, _ := answer[mailcmd.FolderChangesAnswer](f, "mail.folder_changes", nil, ""); len(again.Refused) != 0 {
		t.Fatalf("after the dismissal %+v", again)
	}
	if _, err := f.run("mail.folder_refusal_dismiss", map[string]string{"id": refused.ID}, ""); code(err) != protocol.CodeNotFound {
		t.Fatalf("dismissed twice: %v", err)
	}
	if _, err := f.run("mail.folder_refusal_dismiss", map[string]string{"id": "f3"}, ""); code(err) != protocol.CodeResolveFailed {
		t.Fatalf("a folder's id: %v", err)
	}

}

// folderDeleteOfflineStep: with the server gone the question is still asked, with no count.
func (f *fixture) folderDeleteOfflineStep(t *testing.T) {
	id := f.folderByPath("Offline").ID
	f.imap.Stop()
	forced, ask, _, _ := f.deleteAsk(id)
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
