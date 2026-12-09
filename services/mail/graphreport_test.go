// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"fmt"
	"testing"

	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/model"
)

// TestGraphQueueReportsThenMoves: each report reaches Graph as reportMessage with no move asked,
// then the message moves as any move; out of Junk to Archive is not junk.
func TestGraphQueueReportsThenMoves(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		from   string
		action func(g *graphMail, id model.MessageID) model.Action
		report string
		to     string
	}{
		{"junk", "inbox", func(_ *graphMail, id model.MessageID) model.Action { return model.Move(id, model.FolderJunk) },
			"junk", "junkemail"},
		{"phishing", "inbox", func(_ *graphMail, id model.MessageID) model.Action {
			return model.MoveReported(id, model.FolderJunk, model.ReportPhishing)
		}, "phish", "junkemail"},
		{"not junk", "junkemail", func(_ *graphMail, id model.MessageID) model.Action { return model.Move(id, model.FolderInbox) },
			"notJunk", "inbox"},
		{"Junk to Archive", "junkemail", func(g *graphMail, id model.MessageID) model.Action {
			return model.MoveTo(id, g.folder(model.FolderArchive).ID)
		}, "notJunk", "archive"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newGraphMail(t)
			s := g.queueOn(nil)
			gid, id := g.messageIn(s, c.from, "Pills")
			g.enqueue(c.action(g, id))
			must(t, s.RunActions(ctx()))
			want := []graphserver.MailReport{{ID: gid, Action: c.report}}
			if got := g.graph.MailReports(); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("reports %+v", got)
			}
			if got := g.folderOf(gid); got != g.folders[c.to] {
				t.Fatalf("Graph has it in %q", got)
			}
			g.noneQueued()
		})
	}
}

// TestAGraphReportRefusedStillMoves: a report Graph refuses for good leaves the move to go ahead;
// one that may work later keeps the change for a retry, nothing moved.
func TestAGraphReportRefusedStillMoves(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		status int
		moved  bool
	}{{403, true}, {400, true}, {429, false}, {503, false}} {
		t.Run(fmt.Sprint(c.status), func(t *testing.T) {
			g := newGraphMail(t)
			s := g.queueOn(nil)
			gid, id := g.messageIn(s, "inbox", "Pills")
			g.graph.RefuseNextReport(c.status)
			g.enqueue(model.Move(id, model.FolderJunk))
			_ = s.RunActions(ctx())
			if moved := g.folderOf(gid) == g.folders["junkemail"]; moved != c.moved {
				t.Fatalf("moved %v", moved)
			}
			if queued := len(g.pending()) > 0; queued == c.moved {
				t.Fatalf("queued %v", queued)
			}
		})
	}
}

// TestAGraphReportWhereTheMailIsOnlyReports: phishing on a mail in Junk is reported, not moved.
func TestAGraphReportWhereTheMailIsOnlyReports(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	gid, id := g.messageIn(s, "junkemail", "Pills")
	g.enqueue(model.MoveReported(id, model.FolderJunk, model.ReportPhishing))
	must(t, s.RunActions(ctx()))
	if got := g.graph.MailReports(); len(got) != 1 || got[0].Action != "phish" || got[0].Move {
		t.Fatalf("reports %+v", got)
	}
	if got := g.folderOf(gid); got != g.folders["junkemail"] {
		t.Fatalf("Graph has it in %q", got)
	}
	for _, r := range g.graph.Requests() {
		if r.Method == "POST" && len(r.Path) > 5 && r.Path[len(r.Path)-5:] == "/move" {
			t.Fatalf("moved by %s", r.Path)
		}
	}
	g.noneQueued()
}

// messageIn is a message Graph has in the well-known folder, synced: its Graph id and its row.
func (g *graphMail) messageIn(s *GraphSyncer, wellKnown, subject string) (string, model.MessageID) {
	g.t.Helper()
	if wellKnown == "inbox" {
		return g.inboxMessage(s, subject)
	}
	gid := g.graph.PutMail(g.folders[wellKnown], g.message(subject, fixedNow))
	kind := model.FolderJunk
	must(g.t, s.SyncFolder(ctx(), g.folder(kind).ID))
	for _, r := range g.rows(kind) {
		if r.Subject == subject {
			return gid, r.ID
		}
	}
	g.t.Fatalf("%s not synced", subject)
	return "", 0
}

// TestAReportGraphKeepsFailingGivesWayToTheMove: a report answered 5xx run after run does not hold
// the move back for ever: after a few runs the message moves without it.
func TestAReportGraphKeepsFailingGivesWayToTheMove(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	s := g.queueOn(nil)
	gid, id := g.messageIn(s, "inbox", "Pills")
	for range 10 {
		g.graph.RefuseNextReport(503)
	}
	g.enqueue(model.Move(id, model.FolderJunk))
	for range maxReportTries + 1 {
		_ = s.RunActions(ctx())
	}
	if got := g.folderOf(gid); got != g.folders["junkemail"] {
		t.Fatalf("Graph has it in %q", got)
	}
	g.noneQueued()
}
