// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build perf

package mail

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// make test-perf's rule (engine/compose/perf_test.go): the large case at most mostRatio times the
// small one, each counted as at least floor.
const (
	mostRatio = 3
	floor     = 5 * time.Millisecond
)

// TestOpeningIsNotSlowedBySyncingSignedMail has the owner open a plain message while a sync
// fetches ten signed messages Graph says carry attachments, with Graph holding the answers to the
// sync's fetches: the open needs one answer of its own and must not wait for one of the sync's, so
// it returns while they are still held.
func TestOpeningIsNotSlowedBySyncingSignedMail(t *testing.T) {
	g := newGraphMail(t)
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	signed := []byte("From: Ann <ann@example.org>\r\nSubject: s\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/signed; micalg=pgp-sha256; protocol=\"application/pgp-signature\"; boundary=\"s\"\r\n\r\n" +
		"--s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nHello.\r\n--s\r\n" +
		"Content-Type: application/pgp-signature; name=\"OpenPGP_signature.asc\"\r\n" +
		"Content-Disposition: attachment; filename=\"OpenPGP_signature.asc\"\r\n\r\nSIG\r\n--s--\r\n")
	for n := range 10 {
		m := g.message(fmt.Sprintf("Signed %d", n), fixedNow.Add(-time.Hour),
			[2]string{"Content-Type", "multipart/signed; micalg=pgp-sha256; protocol=\"application/pgp-signature\"; boundary=\"s\""})
		m.HasAttachments, m.MIME = true, signed
		g.graph.PutMail(g.folders["inbox"], m)
	}
	plain := g.message("Plain", fixedNow.Add(-time.Minute))
	plain.MIME = []byte("From: Ann <ann@example.org>\r\nSubject: Plain\r\n\r\nHello.")
	plainID := g.graph.PutMail(g.folders["inbox"], plain)
	g.graph.HoldAnswers(func(r graphserver.Request) bool {
		return strings.HasSuffix(r.Path, "/$value") && !strings.Contains(r.Path, plainID)
	})
	defer g.graph.ReleaseAnswers()
	done := make(chan error, 1)
	go func() { done <- s.SyncFolder(ctx(), g.folder(model.FolderInbox).ID) }()
	wait.Until(t, "the sync fetches a signed message", func() bool { return g.graph.HeldAnswers() > 0 })
	var open model.MessageID
	wait.Until(t, "the plain message is listed", func() bool {
		for _, r := range g.rows(model.FolderInbox) {
			if r.Subject == plain.Subject {
				open = r.ID
			}
		}
		return open != 0
	})
	wait.Returns(t, "the open while the sync's fetches are held", func() { must(t, g.c.FetchBody(ctx(), open)) })
	if g.graph.HeldAnswers() == 0 {
		t.Fatal("the sync's fetches were answered before the open returned: the check proved nothing")
	}
	g.graph.ReleaseAnswers()
	must(t, wait.Recv(t, "the sync", done))
}

// TestKeepingBodiesDoesNotGrowWithTheirNumber times adding the bodies kept, newest first and all on
// one date, for 500 and for 50,000: an add on the large set takes at most mostRatio times one on
// the small.
func TestKeepingBodiesDoesNotGrowWithTheirNumber(t *testing.T) {
	newest := func(i int) time.Time {
		return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Duration(i) * time.Second)
	}
	sameDate := func(int) time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	for name, date := range map[string]func(int) time.Time{"newest first": newest, "one date": sameDate} {
		perAdd := func(n int) time.Duration {
			started := time.Now()
			var k keptBodies
			for i := range n {
				k.add(model.MessageID(i+1), date(i))
			}
			return time.Since(started) / time.Duration(n)
		}
		small, large := max(perAdd(500), time.Microsecond), perAdd(50_000)
		t.Logf("kept bodies, %s: an add %v at 500, %v at 50,000", name, small, large)
		if large > mostRatio*small {
			t.Errorf("%s: an add takes %v at 50,000 against %v at 500", name, large, small)
		}
	}
}

// mimeRequests is the paths of the message bodies Graph was asked for.
func mimeRequests(g *graphMail) []string {
	var out []string
	for _, r := range g.graph.Requests() {
		if strings.HasSuffix(r.Path, "/$value") {
			out = append(out, r.Path)
		}
	}
	return out
}
