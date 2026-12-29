// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	skipping "github.com/outwright/outwright-engine/fakes/pauses"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// TestSessionAgainstTheFakeServer is the client from the first connection to the last command, against the
// fake IMAP server (and scripted servers where a server's misbehaviour is the point): signing in, folders,
// messages and their parts, flags and moves, the extensions, resync, the waits a busy server asks for, and
// what a hostile or silent server does to a call.
func TestSessionAgainstTheFakeServer(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AddFolder("Sent", `\Sent`)
	s.AddFolder("Skr&AOQ-ppost", "")
	s.AddFolder("Archive", `\Archive`)
	s.AddFolder("Drafts", `\Drafts`)
	s.SetUIDValidity("INBOX", 777)

	if !t.Run("sign in: TLS or required STARTTLS, the password never shown, tokens, a server that cannot be trusted", func(t *testing.T) {
		wrong := connected(t, s)
		err := wrong.Login(bg, imapserver.User, secret(`wrong"pass`))
		if kindOf(err) != KindAuthenticationFailed || s.LoginAttempts() != 1 {
			t.Fatalf("got %v after %d attempts", err, s.LoginAttempts())
		}
		for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
			if strings.Contains(fmt.Sprintf(format, err), "wrong") {
				t.Fatalf("%s shows the password", format)
			}
		}

		ca := fakes.NewCA(t)
		upgrading := imapserver.Start(t, imapserver.Options{StartTLS: true, STARTTLSConfig: ca.ServerConfig(t)})
		encrypted := imapserver.Start(t, imapserver.Options{TLS: ca.ServerConfig(t)})
		for _, run := range []struct {
			s   *imapserver.Server
			sec lineconn.Security
		}{{upgrading, lineconn.StartTLS}, {encrypted, lineconn.TLS}} {
			c, err := Connect(bg, endpointOf(run.s, run.sec), lineconn.Options{RootCAs: ca.Pool()})
			if err != nil {
				t.Fatal(err)
			}
			if c.Capabilities()["STARTTLS"] || c.Capabilities()["LOGINDISABLED"] {
				t.Errorf("%s: capabilities from before TLS kept", run.sec)
			}
			if err := c.Login(bg, imapserver.User, secret(imapserver.Password)); err != nil {
				t.Errorf("%s: %v", run.sec, err)
			}
			c.Logout(bg)
		}
		stripped := imapserver.Start(t, imapserver.Options{StartTLS: true, STARTTLSConfig: ca.ServerConfig(t)})
		stripped.StripStartTLS()
		injecting := imapserver.Start(t, imapserver.Options{StartTLS: true, STARTTLSConfig: ca.ServerConfig(t)})
		injecting.SendAfterStartTLS("* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN] injected")
		attempts := func() int {
			return encrypted.LoginAttempts() + upgrading.LoginAttempts() + injecting.LoginAttempts() + stripped.LoginAttempts()
		}
		signedAlready := attempts()
		for _, c := range []struct {
			name string
			e    lineconn.Endpoint
			o    lineconn.Options
			want Kind
		}{
			{"no STARTTLS offered", endpointOf(s, lineconn.StartTLS), lineconn.Options{}, KindStartTLSNotOffered},
			{"STARTTLS stripped", endpointOf(stripped, lineconn.StartTLS), lineconn.Options{RootCAs: ca.Pool()}, KindStartTLSNotOffered},
			{"untrusted over TLS", endpointOf(encrypted, lineconn.TLS), lineconn.Options{}, KindCertificate},
			{"untrusted after STARTTLS", endpointOf(upgrading, lineconn.StartTLS), lineconn.Options{}, KindCertificate},
			{"unknown host", lineconn.Endpoint{Host: fakes.UnknownHost, Port: 993, Security: lineconn.TLS}, lineconn.Options{Dial: fakes.Dial}, KindUnknownHost},
			{"data before TLS", endpointOf(injecting, lineconn.StartTLS), lineconn.Options{RootCAs: ca.Pool()}, KindDataBeforeTLS},
		} {
			if _, err := Connect(bg, c.e, c.o); kindOf(err) != c.want || errors.Is(err, ErrNet) {
				t.Errorf("%s: %v (kind %d), want kind %d", c.name, err, kindOf(err), c.want)
			}
		}
		if n := attempts() - signedAlready; n != 0 {
			t.Errorf("%d passwords went to a server not verified", n)
		}

		// What a server offers only once signed in is used once signed in, and a sign-in past its limit is refused.
		limited := imapserver.Start(t, imapserver.Options{})
		limited.KeepDovecotLimits(2, 0)
		early := connected(t, limited)
		if early.Capabilities()["MOVE"] {
			t.Error("MOVE before signing in")
		}
		if err := early.Login(bg, imapserver.User, secret(imapserver.Password)); err != nil || !early.Capabilities()["MOVE"] {
			t.Errorf("no MOVE once signed in: %v", err)
		}
		signedIn(t, limited)
		third := connected(t, limited)
		if err := third.Login(bg, imapserver.User, secret(imapserver.Password)); err == nil || limited.PeakSignedIn() != 2 || limited.LimitRefusals() != 1 {
			t.Errorf("a third sign-in: %v, peak %d, refusals %d", err, limited.PeakSignedIn(), limited.LimitRefusals())
		}

		// XOAUTH2 and OAUTHBEARER, with and without SASL-IR: refused tokens, no echo, no line breaks on the wire.
		for _, saslIR := range []bool{true, false} {
			ts, c := tokenServer(t, saslIR)
			ts.OfferOAuthBearer(openIDConfiguration)
			ts.AcceptToken("t", "jo")
			if c.Capabilities()["SASL-IR"] != saslIR {
				t.Fatalf("SASL-IR %v offered as %v", saslIR, c.Capabilities()["SASL-IR"])
			}
			if err := c.AuthenticateXOAuth2(bg, imapserver.User, secret("expired-token")); kindOf(err) != KindAuthenticationFailed ||
				strings.Contains(fmt.Sprintf("%#v", err), "expired-token") {
				t.Errorf("a refused token: %v", err)
			}
			if err := c.AuthenticateXOAuth2(bg, imapserver.User, secret("abc\r\nA1 LOGOUT")); kindOf(err) != KindAuthenticationFailed || len(ts.TokenAttempts()) != 1 {
				t.Errorf("a token with a line break: %v, %d attempts", err, len(ts.TokenAttempts()))
			}
			if err := c.AuthenticateXOAuth2(bg, "jk@exa\r\nmple.org\x00", secret(token)); err != nil {
				t.Fatal(err)
			}
			hasInbox(t, c)
			if a := ts.TokenAttempts(); len(a) != 2 || a[1].User != "jk@example.org" || a[1].InitialResponse != saslIR || !a[1].Accepted ||
				!slices.Equal(accepted(a), []bool{false, true}) || c.ResyncMode() != ResyncQResync {
				t.Errorf("SASL-IR %v: attempts %+v", saslIR, a)
			}
			bearer := connected(t, ts)
			if err := bearer.AuthenticateOAuthBearer(bg, "jo", "mail.example.org", 993, secret("stale")); kindOf(err) != KindAuthenticationFailed {
				t.Errorf("a stale bearer token: %v", err)
			}
			if err := bearer.AuthenticateOAuthBearer(bg, "jo", "mail.example.org", 993, secret("t")); err != nil {
				t.Fatal(err)
			}
			if a := ts.TokenAttempts(); a[len(a)-1].Host != "mail.example.org" || a[len(a)-1].Port != "993" || !a[len(a)-1].Accepted {
				t.Errorf("the bearer attempt %+v", a[len(a)-1])
			}
		}
		_, probed := tokenServer(t, true)
		if _, ok := probed.ProbeOAuthBearer(bg, "mail.example.org", 993); ok {
			t.Error("a probe of a server without OAUTHBEARER")
		}
		plain := connected(t, imapserver.Start(t, imapserver.Options{}))
		if err := plain.AuthenticateXOAuth2(bg, imapserver.User, secret(token)); kindOf(err) != KindExtensionMissing {
			t.Errorf("XOAUTH2 not offered: %v", err)
		}
		bs, bc := bearerServer(t)
		if failure, ok := bc.ProbeOAuthBearer(bg, "mail.example.org", 993); !ok || !strings.Contains(string(failure), openIDConfiguration) || len(bs.TokenAttempts()) != 1 {
			t.Errorf("the probe: %q %v", failure, ok)
		}
		if err := bc.AuthenticateOAuthBearer(bg, "jo", "mail.example.org", 993, secret("t")); err != nil {
			t.Error(err)
		}
		for _, text := range trickyOAuthBearerChallenges {
			checkOAuthBearerChallenge(t, text)
		}
		if got, ok := oauthBearerFailure("eyJhIjoxfQ=="); !ok || string(got) != `{"a":1}` {
			t.Errorf("a challenge: %q %v", got, ok)
		}
		if _, ok := oauthBearerFailure("bm90IGpzb24="); ok {
			t.Error("a challenge that is not JSON was taken")
		}

		// What a refusal of a sign-in means: only a refused credential is a refusal.
		for _, c := range []struct {
			code    string
			times   int
			refused bool
		}{
			{"UNAVAILABLE", retry.Tries + 1, false}, {"SERVERBUG", 1, false}, {"AUTHENTICATIONFAILED", 1, true}, {"EXPIRED", 1, true},
			{"AUTHORIZATIONFAILED", 1, true}, {"CONTACTADMIN", 1, true}, {"ALERT", 1, true}, {"PRIVACYREQUIRED", 1, true}, {"XOWN", 1, true},
		} {
			for _, verb := range []string{"LOGIN", "AUTHENTICATE"} {
				ts := imapserver.Start(t, imapserver.Options{})
				ts.AcceptToken(token, "")
				tm := defaultTiming()
				tm.waits = skipping.Skipped()
				client, err := connectWith(bg, endpointOf(ts, lineconn.PlainLoopbackOnly), lineconn.Options{}, tm)
				if err != nil {
					t.Fatal(err)
				}
				ts.AskToWait(verb, c.code, c.times)
				if verb == "LOGIN" {
					err = client.Login(bg, imapserver.User, secret(imapserver.Password))
				} else {
					err = client.AuthenticateXOAuth2(bg, imapserver.User, secret(token))
				}
				var e *Error
				if !errors.As(err, &e) || errors.Is(err, ErrAuthenticationFailed) != c.refused || e.Code != c.code {
					t.Errorf("%s NO [%s]: %v", verb, c.code, err)
				}
				_ = client.Close()
			}
		}
		for answer, check := range map[string]func(*Error) bool{
			" NO Invalid credentials": func(e *Error) bool { return e.Kind == KindAuthenticationFailed },
			" BAD [CLIENTBUG] What":   func(e *Error) bool { return e.Kind == KindBad && e.Command == "LOGIN" && e.Text == "" },
		} {
			e := scripted(t, []string{"* OK [CAPABILITY IMAP4rev1] ready"}, func(tag, line string) []string {
				if strings.Contains(line, " LOGIN ") {
					return []string{tag + answer}
				}
				return []string{tag + " OK done"}
			})
			c, err := connectWith(bg, e, lineconn.Options{}, quick())
			if err != nil {
				t.Fatal(err)
			}
			var ie *Error
			if err := c.Login(bg, "user", secret("pass")); !errors.As(err, &ie) || !check(ie) {
				t.Errorf("%q: %#v", answer, err)
			}
			_ = c.Close()
		}
		for _, answer := range trickySignInAnswers {
			checkSignInAnswer(t, []byte(answer))
		}
	}) {
		return
	}

	c := signedIn(t, s)
	if !t.Run("folders: listed with roles, created from display names, renamed, deleted, subscribed, counted", func(t *testing.T) {
		if !c.Capabilities()["IDLE"] {
			t.Fatalf("capabilities %v", c.Capabilities())
		}
		folders, err := c.ListFolders(bg)
		if err != nil {
			t.Fatal(err)
		}
		if f, _ := folderBy(folders, func(f Folder) bool { return f.Role == RoleInbox }); f.Path != "INBOX" {
			t.Fatalf("inbox %+v", f)
		}
		junk, ok := folderBy(folders, func(f Folder) bool { return f.Role == RoleJunk })
		if !ok || junk.Name != "Skräppost" || junk.Path != "Skr&AOQ-ppost" {
			t.Fatalf("junk %+v", junk)
		}
		for _, name := range []string{"Skräppost", "Nowhere"} {
			if _, err := c.Select(bg, name); !is(err, KindFolderMissing, name) {
				t.Errorf("select %s: %v", name, err)
			}
		}
		for _, name := range []string{"Kvitton", "R&D", "Evil\r\nA9 DELETE INBOX", `a"b\c`} {
			if err := c.Create(bg, name); err != nil {
				t.Fatalf("%q: %v", name, err)
			}
		}
		if err := c.CreatePath(bg, EncodeUTF7("Ränta")); err != nil {
			t.Fatal(err)
		}
		paths := pathsOn(t, c)
		for _, want := range []string{"Kvitton", "R&-D", "EvilA9 DELETE INBOX", `a"b\c`, "R&AOQ-nta", "INBOX"} {
			if !slices.Contains(paths, want) {
				t.Errorf("%q missing from %q", want, paths)
			}
		}
		if err := c.CreatePath(bg, "Kvitton"); err != nil {
			t.Errorf("an existing folder: %v", err)
		}
		for _, p := range []string{"Work", "Work/2026", "Work/2026/Q1", "Workshop"} {
			s.AddFolder(p, "")
		}
		under, err := c.ListUnder(bg, "Work", "/")
		var got []string
		for _, f := range under {
			got = append(got, f.Path)
		}
		slices.Sort(got)
		if want := []string{"Work", "Work/2026", "Work/2026/Q1"}; err != nil || !slices.Equal(got, want) {
			t.Errorf("under Work: %q, %v", got, err)
		}
		if err := c.Rename(bg, "Work", "Jobs"); err != nil {
			t.Fatal(err)
		}
		if got := pathsOn(t, c); !slices.Contains(got, "Jobs/2026/Q1") || slices.Contains(got, "Work/2026") || !slices.Contains(got, "Workshop") {
			t.Errorf("after the rename %q", got)
		}
		if err := c.Delete(bg, "Jobs"); err == nil {
			t.Error("a folder with a subfolder was deleted")
		}
		for _, p := range []string{"Jobs/2026/Q1", "Jobs/2026", "Jobs", "Gone"} {
			if err := c.Delete(bg, p); err != nil {
				t.Errorf("delete %s: %v", p, err)
			}
		}
		if err := c.Subscribe(bg, "Workshop"); err != nil || !slices.Contains(s.Subscribed(), "Workshop") {
			t.Errorf("subscribe: %v %q", err, s.Subscribed())
		}
		if err := c.Unsubscribe(bg, "Workshop"); err != nil || slices.Contains(s.Subscribed(), "Workshop") {
			t.Errorf("unsubscribe: %v %q", err, s.Subscribed())
		}
		s.Deliver(message("w"), "Workshop")
		if n, err := c.MessageCount(bg, "Workshop"); err != nil || n != 1 {
			t.Errorf("count %d, %v", n, err)
		}
		s.Refuse("RENAME", "Workshop", "NO [CANNOT]", 1)
		if err := c.Rename(bg, "Workshop", "Shop"); kindOf(err) != KindNo {
			t.Errorf("a refused rename: %v", err)
		}
		if err := c.Rename(bg, "Workshop", "Shop"); err != nil {
			t.Errorf("the rename after: %v", err)
		}
		// The namespace is read once; a server with folders under INBOX says so.
		under2 := imapserver.Start(t, imapserver.Options{})
		under2.KeepFoldersUnderInbox(true)
		nsClient := signedIn(t, under2)
		for range 2 {
			if ns, err := nsClient.PersonalNamespace(bg); err != nil || ns == nil || *ns != (Namespace{Prefix: "INBOX.", Delimiter: "."}) {
				t.Errorf("namespace %+v, %v", ns, err)
			}
		}
		under2.AddFolder("INBOX.Archive", "")
		if n := countServed(under2, "NAMESPACE"); n != 1 {
			t.Errorf("NAMESPACE asked %d times", n)
		}
		if err := nsClient.Create(bg, "INBOX.Archive"); err != nil {
			t.Errorf("an existing folder under INBOX: %v", err)
		}
		if err := nsClient.Create(bg, "Archive"); err == nil {
			t.Error("a refused CREATE succeeded")
		}
		if ns, err := c.PersonalNamespace(bg); err != nil || ns != nil {
			t.Errorf("without NAMESPACE: %+v, %v", ns, err)
		}
		for in, want := range map[string]string{"Skr&AOQ-ppost": "Skräppost", "Borttaget": "Borttaget", "A&-B": "A&B"} {
			if got, ok := DecodeUTF7(in); !ok || got != want || EncodeUTF7(want) != in {
				t.Errorf("%s: %q", in, got)
			}
		}
		for _, in := range []string{"Bad&AOQ", "Bad&!!!-", "Rawä"} {
			if _, ok := DecodeUTF7(in); ok {
				t.Errorf("%q decoded", in)
			}
		}
		for _, name := range []string{"Ärenden/Över", "日本語", "A&B", "Tom 😀 mapp"} {
			if got, ok := DecodeUTF7(EncodeUTF7(name)); !ok || got != name {
				t.Errorf("%s round trip: %q", name, got)
			}
		}
	}) {
		return
	}

	var uids []uint32
	var sent [][]byte
	if !t.Run("messages: summaries, keywords, bodies in ranges and streamed, searches, parts and BINARY", func(t *testing.T) {
		for i := range 3 {
			raw := mail("body "+string(rune('a'+i)), recent, strings.Repeat("line\r\n", 5*(i+1)))
			flags := []string(nil)
			if i == 1 {
				flags = []string{"$Junk", "$Phishing", `\Seen`}
			}
			uids = append(uids, s.Deliver(raw, "INBOX", flags...))
			sent = append(sent, raw)
		}
		old := s.Deliver(mail("old", "Mon, 06 Jan 2020 10:00:00 +0000", "Hello there"), "INBOX")
		plain := s.Deliver([]byte(structureMessage), "INBOX")
		encrypted := s.Deliver([]byte(encryptedMessage), "INBOX")
		if st, err := c.Select(bg, "INBOX"); err != nil || st.UIDValidity != 777 || st.Exists != 6 || st.UIDNext != 7 {
			t.Fatalf("select %+v, %v", st, err)
		}
		sums, err := c.Summaries(bg, uids)
		if err != nil || len(sums) != 3 || !bytes.Equal(sums[0].Whole, sent[0]) || sums[0].Size != len(sent[0]) ||
			!bytes.Contains(sums[0].Headers, []byte("Subject: body a")) || !slices.Equal(sums[1].Keywords, []string{"$Junk", "$Phishing"}) ||
			!slices.Equal(sums[1].Flags, []string{`$Junk`, `$Phishing`, `\Seen`}) || !sums[0].InternalDate.Equal(time.Unix(1_793_959_200, 0)) {
			t.Fatalf("summaries %+v, %v", sums, err)
		}
		exactly := s.Deliver(mail("exactly", recent, strings.Repeat("x", sampleBytes-2)), "INBOX")
		if got, err := c.Summaries(bg, []uint32{exactly}); err != nil || len(got) != 1 || got[0].Whole != nil {
			t.Errorf("text of exactly the sample's size held whole: %v", err)
		}
		odd := imapserver.Start(t, imapserver.Options{})
		oddUID := odd.Deliver(sent[0], "INBOX")
		odd.ReportSizesAs(len(sent[0]) + 100)
		if got, err := inbox(t, odd).Summaries(bg, []uint32{oddUID}); err != nil || len(got) != 1 || got[0].Whole != nil {
			t.Errorf("a message whose size does not add up held whole: %v", err)
		}
		odd.OmitSizes()
		if _, ok, err := inbox(t, odd).Size(bg, oddUID); err != nil || ok {
			t.Errorf("a server giving no size: %v %v", ok, err)
		}
		if none, err := c.Summaries(bg, nil); err != nil || len(none) != 0 {
			t.Errorf("none: %v, %v", none, err)
		}

		var streamed []uint32
		s.ForgetServedCommands()
		err = c.FetchBodies(bg, uids, func(uid uint32, raw []byte) error {
			if i := slices.Index(uids, uid); i < 0 || !bytes.Equal(raw, sent[i]) {
				t.Errorf("uid %d: %q", uid, raw)
			}
			streamed = append(streamed, uid)
			return nil
		})
		if err != nil || !slices.Equal(streamed, uids) || len(servedWith(s, "FETCH")) != 1 {
			t.Errorf("streamed %v, %v, %d FETCH commands", streamed, err, len(servedWith(s, "FETCH")))
		}
		stop, calls := errors.New("full"), 0
		err = c.FetchBodies(bg, uids, func(uint32, []byte) error {
			calls++
			if calls == 2 {
				return stop
			}
			return nil
		})
		if !errors.Is(err, stop) || calls != 2 {
			t.Errorf("err %v after %d calls", err, calls)
		}
		if b, err := c.Body(bg, uids[2]); err != nil || !bytes.Equal(b, sent[2]) {
			t.Errorf("the connection after a stop: %v", err)
		}
		// An answer far past what was asked is a violation, and a set the caller stopped is not downloaded to its end.
		bigServer := imapserver.Start(t, imapserver.Options{})
		var bigUIDs []uint32
		bigTotal := 0
		for i := range 5 {
			raw := mail("big "+string(rune('a'+i)), recent, strings.Repeat("line of text\r\n", 150))
			bigUIDs = append(bigUIDs, bigServer.Deliver(raw, "INBOX"))
			bigTotal += len(raw)
		}
		bc := inbox(t, bigServer)
		bc.timing.setSlack, bc.timing.drain = 1, 1000
		if err := bc.FetchBodiesWithin(bg, bigUIDs, 10, func(uint32, []byte) error { return nil }); kindOf(err) != KindProtocolViolation || !bc.Broken() {
			t.Errorf("an answer past what was asked: %v", err)
		}
		bc = inbox(t, bigServer)
		bc.timing.setSlack, bc.timing.drain = 1, 1000
		bigServer.HoldFetchAfter(1)
		stopIt := errors.New("give way")
		wait.Returns(t, "the FETCH the caller stopped to end", func() {
			err = bc.FetchBodiesWithin(bg, bigUIDs, bigTotal, func(uint32, []byte) error { return stopIt })
		})
		if !errors.Is(err, stopIt) || !bc.Broken() {
			t.Errorf("a stopped set: %v, broken %v", err, bc.Broken())
		}
		if _, err := c.Select(bg, "INBOX"); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Body(bg, 99); kindOf(err) != KindNo {
			t.Errorf("a missing body: %v", err)
		}
		if n, ok, err := c.Size(bg, uids[0]); err != nil || !ok || n != len(sent[0]) {
			t.Errorf("size %d %v, %v", n, ok, err)
		}
		if _, _, err := c.Size(bg, 99); !errors.Is(err, ErrMessageGone) {
			t.Errorf("a missing message's size: %v", err)
		}
		whole := sent[2]
		var got []byte
		for offset := 0; offset <= len(whole); offset += 40 {
			part, all, err := c.BodyRange(bg, uids[2], offset, 40)
			if err != nil || all || !bytes.Equal(part, whole[offset:min(len(whole), offset+40)]) {
				t.Fatalf("range at %d: %v %v", offset, all, err)
			}
			got = append(got, part...)
		}
		if !bytes.Equal(got, whole) {
			t.Error("the ranges are not the body")
		}
		if _, _, err := c.BodyRange(bg, 99, 0, 40); !errors.Is(err, ErrMessageGone) {
			t.Errorf("a missing message's range: %v", err)
		}
		// A server that does not keep to a range: the whole for a first range is told apart, any other answer is no.
		for name, quirk := range map[string]func(*imapserver.Server){
			"ignores ranges":     func(q *imapserver.Server) { q.IgnoreRanges() },
			"answers from start": func(q *imapserver.Server) { q.AnswerRangesFromTheStart() },
			"answers NIL at end": func(q *imapserver.Server) { q.NilFromTheEnd(0) },
		} {
			q := imapserver.Start(t, imapserver.Options{})
			qUID := q.Deliver(whole, "INBOX")
			qc := inbox(t, q)
			quirk(q)
			switch name {
			case "ignores ranges":
				if part, all, err := qc.BodyRange(bg, qUID, 0, 40); err != nil || !all || !bytes.Equal(part, whole) {
					t.Errorf("%s: the whole for a first range: %v %v", name, all, err)
				}
				if _, _, err := qc.BodyRange(bg, qUID, 40, 40); !errors.Is(err, ErrNo) {
					t.Errorf("%s: the whole for a later range: %v", name, err)
				}
			case "answers from start":
				if _, _, err := qc.BodyRange(bg, qUID, 40, 40); !errors.Is(err, ErrNo) {
					t.Errorf("%s: a range from another place: %v", name, err)
				}
			default:
				if _, _, err := qc.BodyRange(bg, qUID, len(whole), 40); !errors.Is(err, ErrRangeNil) {
					t.Errorf("%s: NIL past the end: %v", name, err)
				}
			}
		}

		since := utc(2026, 5, 1)
		for _, q := range []struct {
			what string
			got  func() ([]uint32, error)
			want []uint32
		}{
			{"between", func() ([]uint32, error) { return c.UIDsBetween(bg, &since, utc(2026, 12, 1)) }, append(slices.Clone(uids), exactly)},
			{"before", func() ([]uint32, error) { return c.UIDsBetween(bg, nil, utc(2021, 1, 1)) }, []uint32{old}},
			{"since", func() ([]uint32, error) { return c.UIDsSince(bg, utc(2026, 10, 1)) }, append(slices.Clone(uids), plain, encrypted, exactly)},
			{"by subject", func() ([]uint32, error) { return c.Search(bg, Search{Subject: []string{"old"}}) }, []uint32{old}},
			{"by text, not subject", func() ([]uint32, error) { return c.Search(bg, Search{Subject: []string{"hello"}}) }, nil},
			{"by sender and age", func() ([]uint32, error) {
				before := utc(2021, 1, 1)
				return c.Search(bg, Search{From: []string{"bo@example.org\r\n"}, Before: &before})
			}, []uint32{old}},
			{"by keyword", func() ([]uint32, error) { return c.UIDsWithKeyword(bg, "$Junk") }, []uint32{uids[1]}},
			{"by a keyword that is no atom", func() ([]uint32, error) { return c.UIDsWithKeyword(bg, "$Kept) ALL (") }, nil},
			{"no criteria", func() ([]uint32, error) { return c.Search(bg, Search{}) }, nil},
		} {
			g, err := q.got()
			sameUIDs(t, q.what, g, err, q.want...)
		}
		s.Deliver([]byte("From: bo@example.org\r\nMessage-ID: <5123@example.org>\r\nSubject: x\r\n\r\nx\r\n"), "INBOX")
		wanted := s.Deliver([]byte("From: bo@example.org\r\nMessage-ID: <123@example.org>\r\nSubject: x\r\n\r\nx\r\n"), "INBOX")
		s.Deliver([]byte("From: bo@example.org\r\nMessage-ID: <123@example.org.uk>\r\nSubject: x\r\n\r\nx\r\n"), "INBOX")
		for _, id := range []string{"123@example.org", "<123@example.org>"} {
			g, err := c.UIDsWithMessageID(bg, id)
			sameUIDs(t, id, g, err, wanted)
		}
		if g, err := c.UIDsWithMessageID(bg, "\r\n"); err != nil || len(g) != 0 {
			t.Errorf("a message id of line breaks: %v %v", g, err)
		}

		s.ForgetServedCommands()
		parts, err := c.Parts(bg, plain, []string{"1.MIME", "1", "2"})
		if err != nil || !strings.Contains(strings.ToLower(string(parts["1.MIME"].Data)), "content-type: text/plain") ||
			!strings.Contains(string(parts["1"].Data), "The minutes.") || parts["2"].Decoded || !strings.Contains(string(parts["2"].Data), "JVBERi0xLjQK") ||
			len(servedWith(s, "BINARY")) != 0 || len(s.ServedCommands()) != 1 {
			t.Errorf("parts %+v %v, served %v", parts, err, s.ServedCommands())
		}
		if _, err := c.Parts(bg, plain, []string{"1]\r\nA LOGOUT"}); err == nil {
			t.Error("a section that is no section was sent")
		}
		up, err := c.PartsUpTo(bg, plain, []string{"1.MIME", "1", "2"}, 4)
		if err != nil || len(up["1"].Data) != 4 || len(up["2"].Data) != 4 || !strings.Contains(strings.ToLower(string(up["1.MIME"].Data)), "content-type") {
			t.Errorf("parts up to 4 octets: %+v %v", up, err)
		}
		structure, err := c.Structure(bg, plain)
		if err != nil || !slices.ContainsFunc(structure, func(p StructurePart) bool { return p.Section == "2" && p.Subtype == "pdf" }) {
			t.Errorf("structure %+v %v", structure, err)
		}
		if slices.ContainsFunc(s.Messages("INBOX"), func(m imapserver.Message) bool { return m.UID == plain && slices.Contains(m.Flags, `\Seen`) }) {
			t.Error("reading parts marked the message read")
		}
		s.OfferBinary()
		bin := signedIn(t, s)
		if _, err := bin.Select(bg, "INBOX"); err != nil {
			t.Fatal(err)
		}
		s.ForgetServedCommands()
		bparts, err := bin.Parts(bg, plain, []string{"2.MIME", "2"})
		if p := bparts["2"]; err != nil || !p.Decoded || string(p.Data) != "%PDF-1.4\n" || bparts["2.MIME"].Decoded || len(servedWith(s, "BINARY.PEEK[2]")) != 1 {
			t.Errorf("BINARY: %+v %v", bparts, err)
		}
		unknown := s.Deliver([]byte(strings.Replace(structureMessage, "Content-Transfer-Encoding: base64", "Content-Transfer-Encoding: x-unknown", 1)), "INBOX")
		if p, err := bin.Parts(bg, unknown, []string{"2"}); err != nil || p["2"].Decoded || !strings.Contains(string(p["2"].Data), "JVBERi0xLjQK") {
			t.Errorf("an unknown encoding: %+v %v", p, err)
		}
		if p, err := bin.PartsUpTo(bg, plain, []string{"1", "2"}, 4); err != nil || len(p["1"].Data) != 4 || len(p["2"].Data) != 4 {
			t.Errorf("BINARY parts up to 4 octets: %+v %v", p, err)
		}

		sums, err = c.Summaries(bg, []uint32{plain, encrypted})
		if err != nil || len(sums) != 2 {
			t.Fatalf("%v", err)
		}
		pdf := slices.IndexFunc(sums[0].Structure, func(p StructurePart) bool { return p.Section == "2" })
		if pdf < 0 || sums[0].Structure[pdf].Name != "minutes.pdf" || sums[0].Structure[pdf].Disposition != "attachment" || sums[0].Structure[pdf].Protected ||
			!slices.ContainsFunc(sums[1].Structure, func(p StructurePart) bool { return p.Protected }) {
			t.Errorf("attachments and protection: %+v / %+v", sums[0].Structure, sums[1].Structure)
		}
	}) {
		return
	}

	if !t.Run("flags, moves, copies, expunges and appends, with and without MOVE and UIDPLUS", func(t *testing.T) {
		uid := s.Deliver(message("flag me"), "INBOX")
		other := s.Deliver(message("leave me"), "INBOX", "$Label1")
		if err := c.SetFlags(bg, []string{`\Seen`, `\Flagged`, "not a flag", ""}, []uint32{uid}, true); err != nil {
			t.Fatal(err)
		}
		flagsOf := func(u uint32) []string {
			i := slices.IndexFunc(s.Messages("INBOX"), func(m imapserver.Message) bool { return m.UID == u })
			return s.Messages("INBOX")[i].Flags
		}
		if f := flagsOf(uid); !slices.Equal(f, []string{`\Flagged`, `\Seen`}) {
			t.Fatalf("flags %v", f)
		}
		if err := c.SetFlags(bg, []string{`\Flagged`}, []uint32{uid}, false); err != nil {
			t.Fatal(err)
		}
		flags, err := c.Flags(bg, []uint32{uid, other})
		if err != nil || len(flags) != 2 || !slices.Equal(flags[uid], []string{`\Seen`}) || !slices.Equal(flags[other], []string{"$Label1"}) {
			t.Errorf("flags %v, %v", flags, err)
		}
		if none, err := c.Flags(bg, nil); err != nil || len(none) != 0 {
			t.Errorf("none: %v, %v", none, err)
		}

		for _, offers := range []struct{ move, uidplus bool }{{true, true}, {false, true}, {false, false}} {
			ms := imapserver.Start(t, imapserver.Options{NoMove: !offers.move, NoUIDPlus: !offers.uidplus})
			ms.AddFolder("Archive", `\Archive`)
			ms.AddFolder("Drafts", `\Drafts`)
			ms.Deliver(message("already archived"), "Archive")
			keep := ms.Deliver(message("keep"), "INBOX")
			first := ms.Deliver(message("move 1"), "INBOX")
			second := ms.Deliver(message("move 2"), "INBOX")
			mc := inbox(t, ms)
			moved, err := mc.Move(bg, []uint32{first, second}, "Archive")
			if err != nil || (offers.uidplus && !maps.Equal(moved, map[uint32]uint32{first: 2, second: 3})) || (!offers.uidplus && len(moved) != 0) {
				t.Errorf("%+v: moved %v, %v", offers, moved, err)
			}
			inboxNow := ms.Messages("INBOX")
			if offers.uidplus || offers.move {
				if got := uidsOf(inboxNow); !slices.Equal(got, []uint32{keep}) {
					t.Errorf("%+v: inbox %v", offers, got)
				}
			} else if len(inboxNow) != 3 || !slices.Contains(inboxNow[2].Flags, `\Deleted`) {
				t.Errorf("%+v: originals not left deleted: %+v", offers, inboxNow)
			}
			if archived := ms.Messages("Archive"); len(archived) != 3 || !bytes.Equal(archived[2].Data, message("move 2")) {
				t.Errorf("%+v: archive %d", offers, len(archived))
			}
			if _, err := mc.Move(bg, []uint32{keep}, "Nowhere"); !is(err, KindFolderMissing, "Nowhere") {
				t.Errorf("%+v: nowhere: %v", offers, err)
			}
			draft := message("draft with åäö")
			dUID, ok, err := mc.Append(bg, draft, "Drafts", []string{`\Draft`, `\Seen`})
			stored := ms.Messages("Drafts")
			if err != nil || ok != offers.uidplus || (ok && dUID != 1) || len(stored) != 1 || !bytes.Equal(stored[0].Data, draft) ||
				!slices.Equal(stored[0].Flags, []string{`\Draft`, `\Seen`}) {
				t.Errorf("%+v: append %d %v %v, stored %d", offers, dUID, ok, err, len(stored))
			}
			if _, _, err := mc.Append(bg, draft, "Nowhere", nil); !is(err, KindFolderMissing, "Nowhere") {
				t.Errorf("%+v: append nowhere: %v", offers, err)
			}
			if !offers.uidplus {
				ms.Deliver(message("gone"), "INBOX", `\Deleted`)
				if err := mc.Expunge(bg, []uint32{keep}); kindOf(err) != KindExtensionMissing {
					t.Errorf("an expunge without UIDPLUS: %v", err)
				}
				mine := ms.Deliver(message("mine"), "INBOX", `\Deleted`)
				theirs := ms.Deliver(message("theirs"), "INBOX", `\Deleted`)
				if alone, err := mc.ExpungeAlone(bg, []uint32{mine}); err != nil || alone {
					t.Errorf("expunge alone with another's deleted message: %v %v", alone, err)
				}
				if !slices.Contains(uidsOf(ms.Messages("INBOX")), theirs) {
					t.Error("another's deleted message was expunged")
				}
			}
		}
		first := s.Deliver(message("one"), "INBOX", `\Deleted`)
		second := s.Deliver(message("two"), "INBOX", `\Deleted`)
		if err := c.Expunge(bg, []uint32{first}); err != nil || !slices.Contains(uidsOf(s.Messages("INBOX")), second) || slices.Contains(uidsOf(s.Messages("INBOX")), first) {
			t.Errorf("expunge named only: %v %v", err, uidsOf(s.Messages("INBOX")))
		}
		hooked := make(chan string, 1)
		s.OnAppend(func(path string, data []byte) { hooked <- path })
		if _, _, err := c.Append(bg, []byte("Subject: hi\r\n\r\nx\r\n"), "INBOX", nil); err != nil || wait.Recv(t, "the append hook", hooked) != "INBOX" {
			t.Errorf("append: %v", err)
		}
		before := countServed(s, "APPEND")
		if _, _, err := c.Append(bg, make([]byte, 64<<20+1), "INBOX", nil); kindOf(err) != KindNo || countServed(s, "APPEND") != before {
			t.Errorf("a message over the limit: %v", err)
		}
	}) {
		return
	}

	if !t.Run("commands on scattered messages are split to stay under the server's line limit", func(t *testing.T) {
		q := imapserver.Start(t, imapserver.Options{})
		q.AddFolder("Archive", `\Archive`)
		q.KeepDovecotLimits(0, 48)
		for range 18 {
			q.Deliver(message("m"), "INBOX")
		}
		qc := inbox(t, q)
		qc.timing.fetchChunk, qc.timing.storeChunk = 3, 3
		var scattered []uint32
		for uid := uint32(2); uid <= 18; uid += 2 {
			scattered = append(scattered, uid)
		}
		if err := qc.SetFlags(bg, []string{`\Seen`}, scattered, true); err != nil {
			t.Fatal(err)
		}
		if got, err := qc.Flags(bg, scattered); err != nil || len(got) != len(scattered) {
			t.Fatalf("flags %v, %v", got, err)
		}
		if got, err := qc.PresentUIDs(bg, scattered); err != nil || len(got) != len(scattered) {
			t.Fatalf("present %v, %v", got, err)
		}
		q.ForgetServedCommands()
		moved, err := qc.Move(bg, scattered, "Archive")
		if err != nil || len(moved) != len(scattered) || len(served(q, "MOVE")) != 3 {
			t.Fatalf("moved %d, %v, in %d commands", len(moved), err, len(served(q, "MOVE")))
		}
		if got := uidsOf(q.Messages("INBOX")); len(got) != 9 || slices.ContainsFunc(got, func(u uint32) bool { return u%2 == 0 }) {
			t.Errorf("left in the inbox: %v", got)
		}
		doomed := []uint32{1, 3, 5, 7, 9}
		if err := qc.SetFlags(bg, []string{`\Deleted`}, doomed, true); err != nil {
			t.Fatal(err)
		}
		if err := qc.Expunge(bg, doomed); err != nil || len(q.Messages("INBOX")) != 4 {
			t.Errorf("expunge: %v, %d left", err, len(q.Messages("INBOX")))
		}
		// Without the split the line is over the limit and the server refuses it.
		qc.timing.storeChunk = 1000
		if err := qc.SetFlags(bg, []string{`\Seen`}, scattered, true); err == nil {
			t.Error("a line over the limit was taken")
		}
	}) {
		return
	}

	if !t.Run("COMPRESS, NOTIFY and ESEARCH are used where offered and sent nowhere else", func(t *testing.T) {
		x := imapserver.Start(t, imapserver.Options{})
		x.OfferCompress()
		x.OfferNotify()
		x.OfferESearch()
		x.AddFolder("Family", "")
		x.AddFolder("Work", "")
		x.Deliver(message("one"), "Family")
		raw := mail("compressed", recent, strings.Repeat("The same line again and again.\r\n", 400))
		big := x.Deliver(raw, "INBOX")
		var want []uint32
		for i := range 5 {
			subject := "invoice"
			if i == 3 {
				subject = "other"
			}
			u := x.Deliver(mail(subject, recent, "Hello"), "INBOX")
			if subject == "invoice" {
				want = append(want, u)
			}
		}
		xc := signedIn(t, x)
		if err := xc.Compress(bg); err != nil {
			t.Fatal(err)
		}
		if _, err := xc.Select(bg, "INBOX"); err != nil {
			t.Fatal(err)
		}
		if body, err := xc.Body(bg, big); err != nil || !bytes.Equal(body, raw) {
			t.Fatalf("the body through the compressed stream: %v", err)
		}
		if in, out := x.CompressedBytes(); in == 0 || out == 0 || out >= len(raw) {
			t.Errorf("compressed bytes: from the client %d, to it %d (the body is %d)", in, out, len(raw))
		}
		x.ForgetServedCommands()
		got, err := xc.Search(bg, Search{Subject: []string{"invoice"}})
		sameUIDs(t, "ranges", got, err, want...)
		if len(servedWith(x, "RETURN (ALL)")) != 1 {
			t.Errorf("not asked for ranges: %v", x.ServedCommands())
		}
		got, err = xc.Search(bg, Search{Subject: []string{"nothing like it"}})
		sameUIDs(t, "none", got, err)

		if err := xc.Notify(bg, []string{"Family", "Work"}); err != nil {
			t.Fatal(err)
		}
		told := xc.Notified()
		if f, ok := told["Family"]; !ok || !f.HasMessages || f.Messages != 1 || !f.HasUIDNext || f.UIDNext != 2 {
			t.Errorf("Family %+v", told)
		}
		if w, ok := told["Work"]; !ok || w.Messages != 0 || w.UIDNext != 1 || len(xc.Notified()) != 0 {
			t.Errorf("Work %+v, or told twice", w)
		}
		handTime(xc)
		go func() { x.WaitUntilIdling(t); x.Deliver(message("two"), "Work") }()
		if r := wait.Recv(t, "the IDLE to hear of Work", idleIn(xc, bg, idleTimeout)); r.err != nil || !r.changed {
			t.Fatalf("the IDLE: %+v", r)
		}
		if w, ok := xc.Notified()["Work"]; !ok || w.UIDNext != 2 || w.Messages != 1 {
			t.Errorf("Work after the delivery %+v", w)
		}
		if err := xc.Notify(bg, nil); err != nil || len(servedWith(x, "NOTIFY NONE")) != 1 {
			t.Errorf("not ended: %v %v", err, x.ServedCommands())
		}
		x.ForgetServedCommands()
		for _, bad := range []string{"", "Fam\r\nA LOGOUT", "Fämily"} {
			if err := xc.Notify(bg, []string{bad}); err == nil {
				t.Errorf("%q sent", bad)
			}
		}
		if len(x.ServedCommands()) != 0 {
			t.Errorf("served %v", x.ServedCommands())
		}
		// Not offered: nothing is sent.
		s.ForgetServedCommands()
		if err := c.Compress(bg); kindOf(err) != KindNo {
			t.Errorf("compress: %v", err)
		}
		if err := c.Notify(bg, []string{"Sent"}); kindOf(err) != KindNo {
			t.Errorf("notify: %v", err)
		}
		if served := s.ServedCommands(); len(served) != 0 {
			t.Errorf("served %v", served)
		}
		if _, err := c.Search(bg, Search{Subject: []string{"invoice"}}); err != nil || len(servedWith(s, "RETURN")) != 0 ||
			!strings.Contains(s.ServedCommands()[0], `UID SEARCH SUBJECT "INVOICE"`) {
			t.Errorf("a search without ESEARCH: %v %v", err, s.ServedCommands())
		}
	}) {
		return
	}

	if !t.Run("METADATA, ID, previews of HTML mail and the keywords a folder keeps", func(t *testing.T) {
		ms, mc := metadataServer(t)
		if !mc.OffersServerMetadata() {
			t.Fatal("METADATA not offered")
		}
		if err := mc.SetServerMetadata(bg, map[string]*string{metadataEntry: text("x"), metadataEntry + "/b": text("y"), "/private/vendor/vendor.example/other": text("z")}); err != nil {
			t.Fatal(err)
		}
		if got, err := mc.ServerMetadata(bg, []string{metadataEntry}); err != nil || !maps.Equal(got, map[string]string{metadataEntry: "x"}) {
			t.Errorf("get %v, %v", got, err)
		}
		if got, err := mc.MetadataEntries(bg, metadataEntry); err != nil || !maps.Equal(got, map[string]string{metadataEntry: "x", metadataEntry + "/b": "y"}) {
			t.Errorf("under a prefix %v, %v", got, err)
		}
		if err := mc.SetServerMetadata(bg, map[string]*string{metadataEntry: nil}); err != nil {
			t.Fatal(err)
		}
		if got, _ := mc.ServerMetadata(bg, []string{metadataEntry}); len(got) != 0 || len(ms.ServerMetadata()) != 2 {
			t.Errorf("nil did not remove: %v", got)
		}
		if err := mc.SetServerMetadata(bg, map[string]*string{metadataEntry: text("räksmörgås")}); kindOf(err) != KindNo {
			t.Errorf("non-ASCII: %v", err)
		}
		ms.RefuseMetadataWrites()
		if err := mc.SetServerMetadata(bg, map[string]*string{metadataEntry: text("x")}); kindOf(err) != KindNo {
			t.Errorf("a refused write: %v", err)
		}
		for _, tc := range []struct {
			answer, code string
			temporary    bool
		}{
			{"[OVERQUOTA] Mailbox is full", "OVERQUOTA", true}, {"[SERVERBUG] Oops", "SERVERBUG", true}, {"[NOPERM] Not yours", "NOPERM", false}, {"Not now", "", false},
		} {
			ms.FailMetadata(tc.answer)
			err := mc.SetServerMetadata(bg, map[string]*string{metadataEntry: text("x")})
			var e *Error
			if !errors.As(err, &e) || e.Code != tc.code || IsTemporary(err) != tc.temporary || e.Command != "SETMETADATA" || (tc.code == "SERVERBUG") != (kindOf(err) == KindUnavailable) {
				t.Errorf("%s: %#v, temporary %v", tc.answer, err, IsTemporary(err))
			}
		}
		for _, code := range []string{"INUSE", "LIMIT", "UNAVAILABLE"} {
			var e *Error
			if err := failure(&completion{status: statusNo, code: code, hasCode: true, text: "Later"}); !errors.As(err, &e) || e.Code != code || !IsTemporary(err) {
				t.Errorf("%s: %#v", code, err)
			}
		}
		if err := c.SetServerMetadata(bg, map[string]*string{metadataEntry: text("x")}); kindOf(err) != KindExtensionMissing || c.OffersServerMetadata() {
			t.Errorf("without METADATA: %v", err)
		}
		if _, err := c.MetadataEntries(bg, "/private"); kindOf(err) != KindExtensionMissing {
			t.Errorf("without METADATA: %v", err)
		}
		if got, err := c.ServerID(bg); err != nil || len(got) != 0 || s.IDRequests() != 0 {
			t.Errorf("without ID: %v %v", got, err)
		}
		ids := imapserver.Start(t, imapserver.Options{})
		ids.Identify(map[string]string{"name": "Dovecot", "version": "2.4.1"})
		if got, err := signedIn(t, ids).ServerID(bg); err != nil || !maps.Equal(got, map[string]string{"name": "Dovecot", "version": "2.4.1"}) {
			t.Errorf("ID %v, %v", got, err)
		}

		h := imapserver.Start(t, imapserver.Options{})
		single := h.Deliver(htmlMail("text/html; charset=utf-8", longHead+"<p>Your key expires</p></body></html>"), "INBOX")
		nested := h.Deliver(htmlMail(`multipart/mixed; boundary="m"`,
			"--m\r\nContent-Type: multipart/alternative; boundary=\"a\"\r\n\r\n"+
				"--a\r\nContent-Type: text/html; charset=iso-8859-1\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n"+
				longHead+"<p>R=E4kningen =E4r h=E4r</p></body></html>\r\n--a--\r\n"+
				"--m\r\nContent-Type: application/pdf; name=\"a.pdf\"\r\nContent-Disposition: attachment; filename=\"a.pdf\"\r\n\r\nJVBERi0=\r\n--m--\r\n"), "INBOX")
		short := h.Deliver(htmlMail("text/html; charset=utf-8", "<p>Short</p>"), "INBOX")
		sums, err := inbox(t, h).Summaries(bg, []uint32{single, nested, short})
		if err != nil || len(sums) != 3 {
			t.Fatalf("%v", err)
		}
		for i, want := range []struct{ section, charset, encoding, text string }{{"1", "utf-8", "7BIT", "Your key expires"}, {"1.1", "iso-8859-1", "QUOTED-PRINTABLE", "R=E4kningen"}} {
			p := sums[i].PreviewPart
			if p == nil || p.Section != want.section || !strings.EqualFold(p.Charset, want.charset) || !strings.EqualFold(p.Encoding, want.encoding) || !bytes.Contains(p.Start, []byte(want.text)) {
				t.Errorf("%d: preview part %+v", i, p)
			}
		}
		if sums[2].PreviewPart != nil && sums[2].PreviewPart.Start != nil {
			t.Error("a short mail's start was fetched again")
		}
	}) {
		return
	}

	if !t.Run("resync: QRESYNC, CONDSTORE or neither, what changed and what vanished", func(t *testing.T) {
		if mode := signedIn(t, imapserver.Start(t, imapserver.Options{})).ResyncMode(); mode != ResyncQResync {
			t.Errorf("QRESYNC offered: %v", mode)
		}
		cond := imapserver.Start(t, imapserver.Options{})
		cond.OfferCondstoreOnly()
		for _, subject := range []string{"a", "b", "c"} {
			cond.Deliver(message(subject), "INBOX")
		}
		cc := signedIn(t, cond)
		if cc.ResyncMode() != ResyncCondStore {
			t.Errorf("CONDSTORE offered: %v", cc.ResyncMode())
		}
		mark, err := cc.Select(bg, "INBOX")
		if err != nil || mark.HighestModSeq == 0 {
			t.Fatalf("mark %+v, %v", mark, err)
		}
		if err := cc.SetFlags(bg, []string{`\Flagged`}, []uint32{1, 3}, true); err != nil {
			t.Fatal(err)
		}
		if got, err := cc.ChangedFlags(bg, mark.HighestModSeq, &[2]uint32{2, 3}); err != nil || !flagsEqual(got, map[uint32][]string{3: {`\Flagged`}}) {
			t.Errorf("changed within the range: %v, %v", got, err)
		}
		if got, err := cc.ChangedFlags(bg, mark.HighestModSeq, nil); err != nil || !flagsEqual(got, map[uint32][]string{1: {`\Flagged`}, 3: {`\Flagged`}}) {
			t.Errorf("changed: %v, %v", got, err)
		}
		neither := imapserver.Start(t, imapserver.Options{})
		neither.OfferNoCondstore()
		if signedIn(t, neither).ResyncMode() != ResyncNone || countServed(neither, "ENABLE") != 0 {
			t.Error("ENABLE sent with nothing to enable")
		}

		q := imapserver.Start(t, imapserver.Options{})
		status, changes := changedSinceMark(t, q, [2]uint32{1, 3}, seenAndExpunged(t))
		if status.HighestModSeq != q.HighestModSeq("INBOX") || changes == nil || !flagsEqual(changes.Flags, map[uint32][]string{1: {`\Seen`}}) || !slices.Equal(vanishedUIDs(changes), []uint32{2}) {
			t.Errorf("status %+v, changes %+v", status, changes)
		}
		q = imapserver.Start(t, imapserver.Options{})
		_, changes = changedSinceMark(t, q, [2]uint32{2, 3}, func(c *Client) {
			if err := c.SetFlags(bg, []string{`\Seen`}, []uint32{1, 3}, true); err != nil {
				t.Fatal(err)
			}
		})
		if changes == nil || !flagsEqual(changes.Flags, map[uint32][]string{3: {`\Seen`}}) {
			t.Errorf("changes kept to the known range: %+v", changes)
		}
		q = imapserver.Start(t, imapserver.Options{})
		q.AnswerResyncBeforeClosed()
		_, changes = changedSinceMark(t, q, [2]uint32{1, 3}, seenAndExpunged(t))
		if changes == nil || !flagsEqual(changes.Flags, map[uint32][]string{1: {`\Seen`}}) || !slices.Equal(vanishedUIDs(changes), []uint32{2}) {
			t.Errorf("changes said before CLOSED: %+v", changes)
		}
		q.WithholdUnselect()
		noUnselect := inbox(t, q)
		if _, changes, err := noUnselect.SelectFrom(bg, "INBOX", &QResyncPoint{UIDValidity: 1, ModSeq: 1, Known: &[2]uint32{1, 1}}); err != nil || changes != nil {
			t.Errorf("no UNSELECT: %+v, %v", changes, err)
		}
		plain := imapserver.Start(t, imapserver.Options{})
		plain.Deliver(message("a"), "INBOX")
		pc := signedIn(t, plain)
		if st, ch, err := pc.SelectFrom(bg, "INBOX", nil); err != nil || st.HighestModSeq == 0 || ch != nil {
			t.Errorf("a plain select: %+v %+v %v", st, ch, err)
		}
		plain.WithholdModSeq("INBOX")
		if st, err := pc.Select(bg, "INBOX"); err != nil || st.HighestModSeq != 0 {
			t.Errorf("withheld: %+v %v", st, err)
		}
		present := imapserver.Start(t, imapserver.Options{})
		for _, subject := range []string{"a", "b", "c"} {
			present.Deliver(message(subject), "INBOX")
		}
		prc := inbox(t, present)
		seenAndExpunged(t)(prc)
		if got, err := prc.PresentUIDs(bg, []uint32{1, 2, 3}); err != nil || !maps.Equal(got, map[uint32]bool{1: true, 3: true}) {
			t.Errorf("present %v, %v", got, err)
		}
		if got, err := prc.PresentUIDs(bg, nil); err != nil || len(got) != 0 {
			t.Errorf("none present: %v %v", got, err)
		}

		// A scripted server: changes said before CLOSED belong to the folder left, a vanished list over the cap is refused.
		e := resyncScripted(t, "ENABLE QRESYNC CONDSTORE", func(tag, line string) []string {
			switch {
			case strings.Contains(line, "ENABLE"):
				return []string{"* ENABLED QRESYNC", tag + " OK enabled"}
			case strings.Contains(line, `SELECT "Archive"`):
				return []string{"* VANISHED 12", `* 4 FETCH (UID 12 FLAGS (\Seen) MODSEQ (30))`, "* OK [CLOSED] left", "* 9 EXISTS", "* OK [UIDVALIDITY 1] v",
					"* OK [HIGHESTMODSEQ 40] m", "* VANISHED (EARLIER) 7", `* 4 FETCH (UID 5 FLAGS (\Flagged) MODSEQ (39))`, tag + " OK selected"}
			case strings.Contains(line, "SELECT"):
				return []string{"* OK [UIDVALIDITY 1] v", "* OK [HIGHESTMODSEQ 40] m", "* VANISHED (EARLIER) " + evenUIDs(maxVanishedRanges+1), tag + " OK selected"}
			}
			return []string{tag + " OK done"}
		})
		st, ch, err := scriptedClient(t, e, quick()).SelectFrom(bg, "Archive", &QResyncPoint{UIDValidity: 1, ModSeq: 3})
		if err != nil || st.Exists != 9 || ch == nil || !slices.Equal(ch.Vanished, [][2]uint32{{7, 7}}) || !flagsEqual(ch.Flags, map[uint32][]string{5: {`\Flagged`}}) {
			t.Errorf("status %+v, changes %+v, %v", st, ch, err)
		}
		if _, _, err := scriptedClient(t, e, quick()).SelectFrom(bg, "INBOX", &QResyncPoint{UIDValidity: 1, ModSeq: 3}); kindOf(err) != KindProtocolViolation {
			t.Errorf("an oversized VANISHED: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a server that asks the client to wait is waited for, never when it refused, never past the last try", func(t *testing.T) {
		w := imapserver.Start(t, imapserver.Options{})
		w.Deliver(message("one"), "INBOX")
		p := newPauses()
		wc := pausedConnect(t, w, p)
		w.AskToWait("SELECT", "UNAVAILABLE", 2)
		done := make(chan struct{})
		var status FolderStatus
		var err error
		go func() { defer close(done); status, err = wc.Select(bg, "INBOX") }()
		p.runOut(p.pausedFor(t, time.Second, done))
		p.runOut(p.pausedFor(t, 2*time.Second, done))
		wait.Recv(t, "the SELECT to return", done)
		tags := tagsOf(served(w, "SELECT"))
		if err != nil || status.Exists != 1 || len(tags) != 3 || len(slices.Compact(slices.Clone(tags))) != 3 {
			t.Fatalf("select %+v, %v, sent with %v", status, err, tags)
		}
		server := serverName(endpointOf(w, lineconn.PlainLoopbackOnly))
		want := []retry.Note{{Protocol: "imap", Server: server, Command: "SELECT", Code: "UNAVAILABLE", Pause: time.Second},
			{Protocol: "imap", Server: server, Command: "SELECT", Code: "UNAVAILABLE", Pause: 2 * time.Second}}
		if got := p.noted(); !slices.Equal(got, want) {
			t.Errorf("noted %+v, want %+v", got, want)
		}

		uid := w.Deliver(message("two"), "INBOX")
		w.AskToWait("FETCH", "INUSE", 1)
		fetched := make(chan struct{})
		go func() { defer close(fetched); _, err = wc.Body(bg, uid) }()
		p.runOut(p.pausedFor(t, time.Second, fetched))
		wait.Recv(t, "the fetch to return", fetched)
		if n := p.noted(); err != nil || n[len(n)-1].Command != "UID FETCH" || n[len(n)-1].Code != "INUSE" {
			t.Errorf("noted by its verb alone: %+v, %v", n, err)
		}
		both := []uint32{uid, w.Deliver(message("three"), "INBOX")}
		w.AskToWait("FETCH", "LIMIT", 1)
		var got []uint32
		streamed := make(chan struct{})
		go func() {
			defer close(streamed)
			err = wc.FetchBodies(bg, both, func(u uint32, _ []byte) error { got = append(got, u); return nil })
		}()
		p.runOut(p.pausedFor(t, time.Second, streamed))
		wait.Recv(t, "the streamed fetch to return", streamed)
		if err != nil || !slices.Equal(got, both) {
			t.Errorf("a streamed fetch asked to wait: %v %v", got, err)
		}

		for _, code := range []string{"OVERQUOTA", "ALERT", "CONTACTADMIN", "SERVERBUG"} {
			r := imapserver.Start(t, imapserver.Options{})
			rp := newPauses()
			rc := pausedConnect(t, r, rp)
			r.AskToWait("SELECT", code, 1)
			var e *Error
			if _, err := rc.Select(bg, "INBOX"); !errors.As(err, &e) || e.Code != code || len(served(r, "SELECT")) != 1 || rp.started() != 0 || len(rp.noted()) != 0 {
				t.Errorf("%s: %v", code, err)
			}
		}

		cx := imapserver.Start(t, imapserver.Options{})
		cp := newPauses()
		cc := pausedConnect(t, cx, cp)
		cx.AskToWait("SELECT", "LIMIT", 1)
		ctx, cancel := context.WithCancel(bg)
		ended := make(chan struct{})
		var cerr error
		go func() { defer close(ended); _, cerr = cc.Select(ctx, "INBOX") }()
		cp.pausedFor(t, time.Second, ended)
		cancel()
		wait.Recv(t, "the SELECT to end with its context", ended)
		if !errors.Is(cerr, context.Canceled) || len(served(cx, "SELECT")) != 1 {
			t.Errorf("a context ended during the wait: %v", cerr)
		}
		next := make(chan struct{})
		go func() { defer close(next); _, cerr = cc.Select(bg, "INBOX") }()
		cp.runOut(cp.pausedFor(t, time.Second, next))
		wait.Recv(t, "the next SELECT", next)
		if cerr != nil {
			t.Errorf("the connection after: %v", cerr)
		}

		var fetches atomic.Int32
		e := scripted(t, []string{ready}, func(tag, line string) []string {
			if strings.Contains(line, "UID FETCH") {
				fetches.Add(1)
				return []string{"* 1 FETCH (UID 1 BODY[] {5}\r\nhello)", tag + " NO [UNAVAILABLE] Try again later"}
			}
			return []string{tag + " OK done"}
		})
		sp := newPauses()
		tm := quick()
		tm.waits = sp.waits
		sc := scriptedClient(t, e, tm)
		if err := sc.FetchBodies(bg, []uint32{1, 2}, func(uint32, []byte) error { return nil }); kindOf(err) != KindUnavailable || fetches.Load() != 1 || sp.started() != 0 {
			t.Errorf("a streamed fetch that answered: %v after %d", err, fetches.Load())
		}

		g := imapserver.Start(t, imapserver.Options{})
		g.ByeAtGreeting("UNAVAILABLE", 2)
		gp := newPauses()
		gtm := defaultTiming()
		gtm.waits = gp.waits
		dialled := make(chan struct{})
		var gc *Client
		go func() {
			defer close(dialled)
			gc, err = connectWith(bg, endpointOf(g, lineconn.PlainLoopbackOnly), lineconn.Options{}, gtm)
		}()
		gp.runOut(gp.pausedFor(t, time.Second, dialled))
		gp.runOut(gp.pausedFor(t, 2*time.Second, dialled))
		wait.Recv(t, "the connect to return", dialled)
		if err != nil || len(g.SessionStarts()) != 3 {
			t.Fatalf("a greeting asking to wait: %v, %d connections", err, len(g.SessionStarts()))
		}
		t.Cleanup(func() { endClient(t, gc) })

		sh := imapserver.Start(t, imapserver.Options{})
		shp := newPauses()
		first, second := pausedConnect(t, sh, shp), pausedConnect(t, sh, shp)
		sh.AskToWait("SELECT", "UNAVAILABLE", 1)
		firstDone, secondDone := make(chan struct{}), make(chan struct{})
		var firstErr, secondErr error
		go func() { defer close(firstDone); _, firstErr = first.Select(bg, "INBOX") }()
		firstWait := shp.pausedFor(t, time.Second, firstDone)
		go func() { defer close(secondDone); _, secondErr = second.Select(bg, "INBOX") }()
		secondWait := shp.pausedFor(t, time.Second, secondDone)
		if n := len(served(sh, "SELECT")); n != 1 {
			t.Errorf("%d SELECTs sent during the pause", n)
		}
		shp.runOut(firstWait)
		secondWait.fire()
		wait.Recv(t, "the first SELECT", firstDone)
		wait.Recv(t, "the second SELECT", secondDone)
		if firstErr != nil || secondErr != nil || len(served(sh, "SELECT")) != 3 {
			t.Errorf("after the shared pause: %v %v", firstErr, secondErr)
		}

		// From then on the commands nobody waits for (retry.Paced) are spaced; the owner's go at once.
		pc := imapserver.Start(t, imapserver.Options{})
		pp := newPauses()
		paced := pausedConnect(t, pc, pp)
		pc.AskToWait("SELECT", "LIMIT", 1)
		selecting := func(ctx context.Context) <-chan struct{} {
			done := make(chan struct{})
			go func() {
				defer close(done)
				if _, err := paced.Select(ctx, "INBOX"); err != nil {
					t.Errorf("select: %v", err)
				}
			}()
			return done
		}
		refused := selecting(bg)
		pp.runOut(pp.pausedFor(t, time.Second, refused))
		wait.Recv(t, "the SELECT sent again", refused)
		wait.Recv(t, "the first command nobody waits for", selecting(retry.Paced(bg)))
		later := selecting(retry.Paced(bg))
		spaced := pp.pausedFor(t, 100*time.Millisecond, later)
		timers := pp.started()
		wait.Recv(t, "the owner's command, held by the spacing", selecting(bg))
		if pp.started() != timers {
			t.Error("the owner's command waited")
		}
		pp.runOut(spaced)
		wait.Recv(t, "the spaced command", later)

		k := imapserver.Start(t, imapserver.Options{})
		waits := skipping.Skipped()
		var gaveUp []retry.Note
		var gmu sync.Mutex
		waits.SetNoted(func(n retry.Note) {
			if n.GaveUp {
				gmu.Lock()
				gaveUp = append(gaveUp, n)
				gmu.Unlock()
			}
		})
		ktm := defaultTiming()
		ktm.waits = waits
		kc, err := connectWith(retry.WithAccount(bg, "a1"), endpointOf(k, lineconn.PlainLoopbackOnly), lineconn.Options{}, ktm)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { endClient(t, kc) })
		if err := kc.Login(bg, imapserver.User, secret(imapserver.Password)); err != nil {
			t.Fatal(err)
		}
		k.AskToWait("SELECT", "LIMIT", retry.Tries+5)
		var e2 *Error
		if _, err := kc.Select(bg, "INBOX"); !errors.As(err, &e2) || e2.Code != "LIMIT" || len(served(k, "SELECT")) != retry.Tries+1 {
			t.Errorf("a server that keeps asking: %v after %d", err, len(served(k, "SELECT")))
		}
		gmu.Lock()
		defer gmu.Unlock()
		if len(gaveUp) != 1 || gaveUp[0].Account != "a1" || gaveUp[0].Command != "SELECT" || gaveUp[0].Code != "LIMIT" {
			t.Errorf("giving up noted %+v", gaveUp)
		}
	}) {
		return
	}

	if !t.Run("a hostile or silent server: bad answers break the client, caps hold, huge structures do not stop a list", func(t *testing.T) {
		e := scripted(t, []string{"* OK [CAPABILITY IMAP4rev1] Ready {5}"}, func(tag, line string) []string {
			switch {
			case strings.Contains(line, "LOGIN"):
				return []string{tag + " OK [CAPABILITY IMAP4rev1] Welcome {3}"}
			case strings.Contains(line, "LIST"):
				return []string{"* OK [ALERT] mind {9}", "A9999 OK not yours", tag + " OK done"}
			}
			return []string{tag + " OK done"}
		})
		lc := scriptedClient(t, e, quick())
		if _, err := lc.ListFolders(bg); kindOf(err) != KindProtocolViolation {
			t.Errorf("a tagged answer to another tag: %v", err)
		}
		if _, err := lc.ListFolders(bg); !isClosed(err) {
			t.Errorf("after: %v", err)
		}
		for _, greeting := range []string{"* CAPABILITY IMAP4rev1", "A1 OK hello", "+ go on", "* NO busy"} {
			if _, err := connectWith(bg, scripted(t, []string{greeting}, nil), lineconn.Options{}, quick()); kindOf(err) != KindProtocolViolation {
				t.Errorf("%q: %v", greeting, err)
			}
		}
		if _, err := connectWith(bg, scripted(t, []string{"* BYE [ALERT] Too many connections"}, nil), lineconn.Options{}, quick()); !is(err, KindNo, "Too many connections") {
			t.Errorf("BYE: %v", err)
		}
		dropped := imapserver.Start(t, imapserver.Options{})
		dropped.DropNextConnection(2)
		dc := signedIn(t, dropped)
		if _, err := dc.Select(bg, "INBOX"); !isClosed(err) {
			t.Errorf("a dropped connection: %v", err)
		}
		if _, err := dc.ListFolders(bg); !isClosed(err) {
			t.Errorf("and it stays closed: %v", err)
		}

		var status []string
		hostile := scripted(t, []string{ready}, func(tag, line string) []string {
			switch {
			case strings.Contains(line, `SELECT "Locked"`):
				return []string{tag + " NO Mailbox is locked"}
			case strings.Contains(line, `SELECT "Gone"`):
				return []string{tag + " NO [NONEXISTENT] Unknown mailbox"}
			case strings.Contains(line, "SELECT"):
				return []string{")))"}
			case strings.Contains(line, "SEARCH"):
				return slices.Repeat([]string{"* OK " + strings.Repeat("x", 300)}, 12)
			case strings.Contains(line, "UID FETCH"):
				leaf := `("text" "plain" NIL NIL NIL "7bit" 1 1)`
				deep := strings.Repeat("(", 60) + leaf + strings.Repeat(` "mixed")`, 60)
				wide := "(" + strings.Repeat("(\"text\" \"plain\" (\"name\" {3}\r\nabc) NIL NIL \"7bit\" 1 1)", 200) + ` "mixed")`
				return []string{`* 1 FETCH (UID 1 FLAGS () RFC822.SIZE 1 BODYSTRUCTURE ` + deep + ` BODY[HEADER] "Subject: a")`,
					`* 2 FETCH (UID 2 FLAGS () RFC822.SIZE 1 BODYSTRUCTURE ` + wide + ` BODY[HEADER] "Subject: b")`,
					`* 3 FETCH (UID 3 FLAGS () RFC822.SIZE 1 BODYSTRUCTURE ` + leaf + ` BODY[HEADER] "Subject: c")`, tag + " OK fetched"}
			}
			status = append(status, line)
			return []string{tag + " OK done"}
		})
		hc := scriptedClient(t, hostile, quick())
		if _, err := hc.Select(bg, "Locked"); !is(err, KindNo, "Mailbox is locked") {
			t.Errorf("locked: %v", err)
		}
		if _, err := hc.Select(bg, "Gone"); !is(err, KindFolderMissing, "Gone") {
			t.Errorf("gone: %v", err)
		}
		sums, err := hc.Summaries(bg, []uint32{1, 2, 3})
		if err != nil || len(sums) != 3 {
			t.Errorf("huge structures stopped the list: %d, %v", len(sums), err)
		}
		htm := quick()
		htm.commandTotal = 2000
		hc2 := scriptedClient(t, hostile, htm)
		if _, err := hc2.UIDsSince(bg, time.Time{}); kindOf(err) != KindProtocolViolation {
			t.Errorf("responses past the total cap: %v", err)
		}
		if _, err := hc2.ListFolders(bg); !isClosed(err) {
			t.Errorf("after the cap: %v", err)
		}
		capped := quick()
		capped.maxUntagged = 20
		cc := scriptedClient(t, scripted(t, []string{ready}, func(tag, line string) []string {
			if strings.Contains(line, "SEARCH") {
				return append(slices.Repeat([]string{"* OK x"}, 25), tag+" OK done")
			}
			return []string{tag + " OK done"}
		}), capped)
		if _, err := cc.UIDsSince(bg, time.Time{}); kindOf(err) != KindProtocolViolation {
			t.Errorf("more untagged answers than a command may collect: %v", err)
		}
		limited := quick()
		limited.readLimits = readLimits{literal: 64, response: 200, literals: 3}
		lit := func(n int) lineconn.Endpoint {
			return scripted(t, []string{ready}, func(tag, line string) []string {
				if strings.Contains(line, "UID FETCH") {
					return []string{"* 1 FETCH (UID 1 BODY[] {" + strconv.Itoa(n) + "}\r\n" + strings.Repeat("x", n) + ")", tag + " OK done"}
				}
				return []string{tag + " OK done"}
			})
		}
		if b, err := scriptedClient(t, lit(64), limited).Body(bg, 1); err != nil || len(b) != 64 {
			t.Errorf("a literal at the limit: %d, %v", len(b), err)
		}
		lc2 := scriptedClient(t, lit(65), limited)
		if _, err := lc2.Body(bg, 1); kindOf(err) != KindProtocolViolation {
			t.Errorf("a literal over the limit: %v", err)
		}
		if _, err := lc2.ListFolders(bg); !isClosed(err) {
			t.Errorf("after: %v", err)
		}
		many := scriptedClient(t, scripted(t, []string{ready}, func(tag, line string) []string {
			if strings.Contains(line, "UID FETCH") {
				return []string{"* 1 FETCH (UID 1 BODY[1] {1}\r\na BODY[2] {1}\r\nb BODY[3] {1}\r\nc BODY[4] {1}\r\nd)", tag + " OK done"}
			}
			return []string{tag + " OK done"}
		}), limited)
		if _, err := many.Summaries(bg, []uint32{1}); kindOf(err) != KindProtocolViolation {
			t.Errorf("more literals than a response may hold: %v", err)
		}
		drip := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
			for _, b := range []byte("* OK this greeting never ends " + strings.Repeat(".", 100)) {
				if c.Write([]byte{b}) != nil {
					return
				}
			}
			_, _ = c.ReadLine()
		})
		dtm := defaultTiming()
		dtm.perRead, dtm.response = 2*wait.Limit, time.Nanosecond
		wait.Returns(t, "the connect to a dripping server", func() {
			_, err = connectWith(bg, lineconn.Endpoint{Host: drip.Host(), Port: drip.Port(), Security: lineconn.PlainLoopbackOnly}, lineconn.Options{}, dtm)
		})
		if kindOf(err) != KindNet || !errors.Is(err, lineconn.ErrTimeout) {
			t.Errorf("a dripping server: %v", err)
		}
		silent, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = silent.Close() })
		go func() {
			for {
				conn, err := silent.Accept()
				if err != nil {
					return
				}
				t.Cleanup(func() { _ = conn.Close() })
			}
		}()
		at, _ := silent.Addr().(*net.TCPAddr)
		gctx := &greetingContext{deadlineContext: newDeadlineContext()}
		stm := defaultTiming()
		stm.perRead, stm.response = 2*wait.Limit, 2*wait.Limit
		connectErr := make(chan error, 1)
		go func() {
			_, err := connectWith(gctx, lineconn.Endpoint{Host: "127.0.0.1", Port: uint16(at.Port), Security: lineconn.PlainLoopbackOnly}, lineconn.Options{}, stm)
			connectErr <- err
		}()
		wait.Until(t, "the connect to wait for the greeting", func() bool { return gctx.watched.Load() > 0 })
		gctx.end()
		if err := wait.Recv(t, "the connect to end with its context", connectErr); err == nil {
			t.Error("connected to a server that never greeted")
		}

		moveScript := scriptedClient(t, scripted(t, []string{"* OK [CAPABILITY IMAP4rev1 MOVE UIDPLUS ENABLE QRESYNC CONDSTORE] Ready"}, func(tag, line string) []string {
			switch {
			case strings.Contains(line, "ENABLE"):
				return []string{"* ENABLED QRESYNC", tag + " OK enabled"}
			case strings.Contains(line, "SELECT"):
				return []string{"* 3 EXISTS", "* OK [UIDVALIDITY 1] v", "* OK [HIGHESTMODSEQ 40] m", tag + " OK selected"}
			case strings.Contains(line, "MOVE"):
				return []string{"* OK [COPYUID 2 7 101] moved", "* VANISHED 7", "* 3 FETCH (UID 9 MODSEQ (12))", tag + " OK moved"}
			}
			return []string{tag + " OK done"}
		}), quick())
		if _, err := moveScript.Select(bg, "INBOX"); err != nil {
			t.Fatal(err)
		}
		if moved, err := moveScript.Move(bg, []uint32{7}, "Archive"); err != nil || !maps.Equal(moved, map[uint32]uint32{7: 101}) {
			t.Errorf("an unsolicited VANISHED during a move: %v, %v", moved, err)
		}
		noEnable := scriptedClient(t, scripted(t, []string{"* OK [CAPABILITY IMAP4rev1 CONDSTORE] Ready"}, func(tag, line string) []string {
			if strings.Contains(line, "ENABLE") {
				return []string{"* ENABLED CONDSTORE", tag + " OK enabled"}
			}
			return []string{tag + " OK done"}
		}), quick())
		if noEnable.ResyncMode() != ResyncNone {
			t.Errorf("ENABLE without the capability: %v", noEnable.ResyncMode())
		}
		for _, answer := range []string{"NO [SERVERBUG] Internal error", "NO [ALERT] Later", "NO no", "BAD what"} {
			summary := `* 1 FETCH (UID 1 FLAGS () RFC822.SIZE 99999 BODYSTRUCTURE ("TEXT" "HTML" ("CHARSET" "utf-8") NIL NIL "7BIT" 99999 9)` +
				` BODY[HEADER] "Content-Type: text/html; charset=utf-8\r\n\r\n" BODY[TEXT]<0> {4096}` + "\r\n" + strings.Repeat("<style>p{}</style>", 228)[:4096] + `)`
			pc := scriptedClient(t, scripted(t, []string{ready}, func(tag, line string) []string {
				switch {
				case strings.Contains(line, "BODY.PEEK[1]<0."):
					return []string{tag + " " + answer}
				case strings.Contains(line, "UID FETCH"):
					return []string{summary, tag + " OK fetched"}
				}
				return []string{tag + " OK done"}
			}), quick())
			if sums, err := pc.Summaries(bg, []uint32{1}); err != nil || len(sums) != 1 || sums[0].PreviewPart == nil || sums[0].PreviewPart.Start != nil {
				t.Errorf("a refused preview (%s): %v", answer, err)
			}
		}
	}) {
		return
	}

	if !t.Run("turns and cancellation: calls wait their turn, a cancelled one sends nothing, a context that ends cuts a running command", func(t *testing.T) {
		x := imapserver.Start(t, imapserver.Options{})
		uid := x.Deliver([]byte("Subject: Hi\r\n\r\nHello\r\n"), "INBOX")
		xc := inbox(t, x)
		x.HoldFetches()
		slow := make(chan error, 1)
		go func() { _, err := xc.Body(bg, uid); slow <- err }()
		wait.Until(t, "the FETCH to be held at the server", func() bool { return x.Held() == 1 })
		errs := make(chan error, 2)
		for range 2 {
			go func() { _, err := xc.ListFolders(bg); errs <- err }()
		}
		wait.Until(t, "two calls to wait for the turn", func() bool { return xc.waitingForTurn() == 2 })
		x.ReleaseFetches()
		if err := wait.Recv(t, "the FETCH to end", slow); err != nil {
			t.Errorf("the held FETCH: %v", err)
		}
		for range 2 {
			if err := wait.Recv(t, "a call to end", errs); err != nil {
				t.Errorf("a call that waited: %v", err)
			}
		}
		if n := xc.waitingForTurn(); n != 0 {
			t.Errorf("%d still counted as waiting", n)
		}

		x.HoldFetches()
		go func() { _, err := xc.Body(bg, uid); slow <- err }()
		wait.Until(t, "the FETCH to be held at the server", func() bool { return x.Held() == 1 })
		ctx, cancel := context.WithCancel(bg)
		waiting := make(chan error, 1)
		go func() { _, err := xc.ListFolders(ctx); waiting <- err }()
		wait.Until(t, "the LIST to wait for its turn", func() bool { return xc.waitingForTurn() == 1 })
		cancel()
		if err := wait.Recv(t, "the cancelled LIST to end", waiting); kindOf(err) != KindCancelled {
			t.Errorf("a cancelled call waiting for its turn: %v", err)
		}
		x.ReleaseFetches()
		if err := wait.Recv(t, "the FETCH to end", slow); err != nil {
			t.Error(err)
		}

		x.HoldFetches()
		dctx := newDeadlineContext()
		ended := make(chan error, 1)
		go func() { _, err := xc.Summaries(dctx, []uint32{uid}); ended <- err }()
		wait.Until(t, "the FETCH to be held at the server", func() bool { return x.Held() == 1 })
		dctx.end()
		if err := wait.Recv(t, "the command to end with its context", ended); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a command whose context ended: %v", err)
		}
		if _, err := xc.Select(bg, "INBOX"); err == nil {
			t.Error("the connection cut short is still used")
		}
		x.ReleaseFetches()
		gone, cancelNow := context.WithCancel(bg)
		cancelNow()
		fresh := inbox(t, x)
		if _, err := fresh.Select(gone, "INBOX"); !errors.Is(err, context.Canceled) {
			t.Errorf("an already cancelled command: %v", err)
		}
		if _, err := fresh.Select(bg, "INBOX"); err != nil {
			t.Errorf("the next command: %v", err)
		}

		// What the wire shows of a command is its verb alone, and a failed one is shown with its time.
		got := observed(t, serverOf(x))
		if _, err := fresh.Select(bg, "INBOX"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := fresh.Append(bg, message("Quarterly secrets"), "INBOX", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := fresh.Summaries(bg, []uint32{1}); err != nil {
			t.Fatal(err)
		}
		requests := got()
		if len(requests) != 3 || requests[0].Op != "SELECT" || requests[1].Op != "APPEND" || requests[2].Op != "UID FETCH" ||
			requests[0].Protocol != "imap" || requests[0].Took <= 0 || requests[0].Started.IsZero() || requests[0].Failed {
			t.Fatalf("observed %+v", requests)
		}
		if text := fmt.Sprintf("%+v", requests); strings.Contains(text, "Quarterly") || strings.Contains(text, imapserver.User) {
			t.Errorf("a request carries what it was about: %s", text)
		}
		fe := scriptedClient(t, scripted(t, []string{ready}, func(tag, line string) []string {
			if strings.Contains(line, "SELECT") {
				return []string{tag + " NO Mailbox is locked"}
			}
			return []string{tag + " OK done"}
		}), quick())
		failed := observed(t, fe.server)
		_, _ = fe.Select(bg, "INBOX")
		if r := failed(); len(r) != 1 || r[0].Op != "SELECT" || !r[0].Failed || r[0].Took <= 0 {
			t.Errorf("a failed command observed: %+v", r)
		}
	}) {
		return
	}
}
