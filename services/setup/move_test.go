// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
)

// A setup moves between two devices found through the neighbours, by a code shown on one and
// scanned on the other: what a wrong code, a stranger, a silent address or an owner who says no
// does, and the steps each side tells.
func TestMoveBetweenDevices(t *testing.T) {
	ctx := context.Background()
	port := func(t *testing.T, nb *fake.Neighbours, service string) int {
		t.Helper()
		return advertisedPort(t, nb, service)
	}

	if !t.Run("a move runs between two ends, once, and the code is gone when the device connects", func(t *testing.T) {
		nb := &fake.Neighbours{}
		code := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
		showing := show(ctx, nb, code, loopback)
		waitAdvertised(t, nb, code.Service)
		scanned, err := adapter.ParsePairingCode(code.Text())
		if err != nil {
			t.Fatal(err)
		}
		sender, err := Scan(ctx, nb, scanned, loopback)
		if err != nil {
			t.Fatal(err)
		}
		defer sender.Close()
		r := wait.Recv(t, "the showing's end", showing)
		if r.err != nil {
			t.Fatal(r.err)
		}
		defer r.c.Close()
		waitGone(t, nb, code.Service, "still advertised once the device connected")
		// A receiving side whose hello went and whose sender then says nothing ends when its owner
		// cancels; the sender hears it stopped.
		{
			nb := &fake.Neighbours{}
			code := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
			showing := show(ctx, nb, code, loopback)
			waitAdvertised(t, nb, code.Service)
			scanned, err := adapter.ParsePairingCode(code.Text())
			if err != nil {
				t.Fatal(err)
			}
			silent, err := Scan(ctx, nb, scanned, loopback)
			if err != nil {
				t.Fatal(err)
			}
			defer silent.Close()
			shown := wait.Recv(t, "the showing's end", showing)
			if shown.err != nil {
				t.Fatal(shown.err)
			}
			defer shown.c.Close()
			if err := silent.OfferCode(ctx, "482913", nil); err != nil {
				t.Fatal(err)
			}
			receiving := Pairing{Exchange: newDevice(t).exchange(), Options: loopback}
			run, cancel := context.WithCancel(ctx)
			ended := make(chan error, 1)
			go func() {
				_, err := receiving.receive(run, shown.c, codeTyped("482913"))
				ended <- err
			}()
			if _, err := silent.ReceiveHello(ctx, 0); err != nil {
				t.Fatal(err)
			}
			cancel()
			if err := wait.Recv(t, "the receiving side's end", ended); err == nil {
				t.Error("a cancelled receive ended well")
			}
			if _, err := silent.ReceiveBundle(ctx); !errors.Is(err, adapter.ErrStopped) {
				t.Errorf("the sender heard %v", err)
			}
		}
		// An owner who cancels while the other device is waited for stops the other device: the
		// sending side while the code is typed there, the receiving side once its code was right and
		// the sending owner is asked.
		for _, sends := range []bool{true, false} {
			nb := &fake.Neighbours{}
			code := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
			showing := show(ctx, nb, code, loopback)
			waitAdvertised(t, nb, code.Service)
			scanned, err := adapter.ParsePairingCode(code.Text())
			if err != nil {
				t.Fatal(err)
			}
			other, err := Scan(ctx, nb, scanned, loopback)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			shown := wait.Recv(t, "the showing's end", showing)
			if shown.err != nil {
				t.Fatal(shown.err)
			}
			defer shown.c.Close()
			run, cancel := context.WithCancel(ctx)
			defer cancel()
			ended := make(chan error, 1)
			var heard error
			if sends {
				sending := Pairing{Exchange: newDevice(t).exchange(), Options: loopback}
				go func() { _, err := sending.send(run, shown.c, &scripted{}); ended <- err }()
				if _, err := other.ReceiveCodeOffer(ctx); err != nil {
					t.Fatal(err)
				}
				cancel()
				heard = other.ReceiveConfirm(ctx)
			} else {
				if err := other.OfferCode(ctx, "482913", nil); err != nil {
					t.Fatal(err)
				}
				receiving := Pairing{Exchange: newDevice(t).exchange(), Options: loopback}
				go func() { _, err := receiving.receive(run, shown.c, codeTyped("482913")); ended <- err }()
				hello, err := other.ReceiveHello(ctx, 0)
				if err != nil {
					t.Fatal(err)
				}
				if err := other.ConfirmCode(ctx, hello); err != nil {
					t.Fatal(err)
				}
				cancel()
				_, heard = other.ReceiveBundle(ctx)
			}
			if err := wait.Recv(t, "the cancelled side's end", ended); err == nil {
				t.Errorf("sends %v: a cancelled move ended well", sends)
			}
			if !errors.Is(heard, adapter.ErrStopped) {
				t.Errorf("sends %v: the other device heard %v", sends, heard)
			}
		}
		if err := r.c.SendHello(ctx, adapter.Hello{Device: "New Mac"}); err != nil {
			t.Fatal(err)
		}
		if name, err := sender.ReceiveHello(ctx, 0); err != nil || name.Device != "New Mac" {
			t.Fatalf("%q %v", name.Device, err)
		}
		if err := sender.SendBundle(ctx, moved); err != nil {
			t.Fatal(err)
		}
		if b, err := r.c.ReceiveBundle(ctx); err != nil || !reflect.DeepEqual(b, moved) {
			t.Fatalf("%+v %v", b, err)
		}
		if err := r.c.SendDone(ctx, adapter.Done{Restored: true}); err != nil {
			t.Fatal(err)
		}
		if restored, err := sender.ReceiveDone(ctx); err != nil || !restored {
			t.Errorf("%v %v", restored, err)
		}
	}) {
		return
	}

	if !t.Run("a stranger answering the browse first, a wrong code and a connection sending garbage get nothing and use the code up", func(t *testing.T) {
		code := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
		attacker, err := adapter.Listen("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		heard := make(chan []byte, 1)
		go func() {
			s, err := attacker.Accept(ctx, wait.Limit)
			if err != nil {
				heard <- nil
				return
			}
			guess := code
			guess.Secret = adapter.GeneratePairingCode(adapter.RoleReceives, "x").Secret
			_, _ = adapter.Connect(ctx, &recording{Stream: s, got: heard}, guess, false, adapter.Times{})
		}()
		nb := &fake.Neighbours{Planted: []platform.Neighbour{{Name: code.Service, Host: "127.0.0.1", Port: attacker.Port()}}}
		bounded, cancel := context.WithCancel(ctx)
		defer cancel()
		showing := show(bounded, nb, code, loopback)
		waitAdvertised(t, nb, code.Service)
		if _, err := Scan(ctx, nb, code, loopback); !errors.Is(err, adapter.ErrHandshakeFailed) {
			t.Fatalf("scan: %v", err)
		}
		if got := wait.Recv(t, "what the attacker read", heard); len(got) != 2+48 {
			t.Errorf("the attacker read %d octets", len(got))
		}
		cancel()
		if r := wait.Recv(t, "the showing's end", showing); !errors.Is(r.err, adapter.ErrConnectionLost) {
			t.Errorf("show: %v", r.err)
		}

		nb2 := &fake.Neighbours{}
		code2 := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
		showing2 := show(ctx, nb2, code2, loopback)
		waitAdvertised(t, nb2, code2.Service)
		wrong := code2
		wrong.Secret = adapter.GeneratePairingCode(adapter.RoleReceives, "x").Secret
		if _, err := Scan(ctx, nb2, wrong, loopback); !errors.Is(err, adapter.ErrHandshakeFailed) {
			t.Errorf("scan: %v", err)
		}
		if r := wait.Recv(t, "the showing's end", showing2); !errors.Is(r.err, adapter.ErrHandshakeFailed) {
			t.Errorf("show: %v", r.err)
		}
		waitGone(t, nb2, code2.Service, "a used code is still advertised")

		nb3 := &fake.Neighbours{}
		code3 := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
		showing3 := show(ctx, nb3, code3, loopback)
		waitAdvertised(t, nb3, code3.Service)
		conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port(t, nb3, code3.Service))))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.Write(bytes.Repeat([]byte{0x00, 0x32, 0xAB}, 40)); err != nil {
			t.Fatal(err)
		}
		if r := wait.Recv(t, "the showing device's end", showing3); !errors.Is(r.err, adapter.ErrHandshakeFailed) {
			t.Errorf("show: %v", r.err)
		}
		waitGone(t, nb3, code3.Service, "a used code is still advertised")
	}) {
		return
	}

	if !t.Run("nothing found times out, a code nobody scans runs out, a probe before the scan leaves the code shown, no neighbours is no move", func(t *testing.T) {
		code := adapter.GeneratePairingCode(adapter.RoleReceives, "x")
		o, timers := timedByHand(loopback)
		done := make(chan error, 1)
		go func() { _, err := Scan(ctx, &fake.Neighbours{}, code, o); done <- err }()
		timers.runOut(t, o.withDefaults().FindWithin)
		if err := wait.Recv(t, "the scan to give up", done); !errors.Is(err, adapter.ErrTimedOut) {
			t.Errorf("got %v", err)
		}

		nb := &fake.Neighbours{}
		oc, ctimers := timedByHand(loopback)
		showing := show(ctx, nb, code, oc)
		waitAdvertised(t, nb, code.Service)
		ctimers.runOut(t, oc.withDefaults().CodeLife)
		if r := wait.Recv(t, "the code to run out", showing); !errors.Is(r.err, adapter.ErrTimedOut) {
			t.Errorf("got %v", r.err)
		}
		waitGone(t, nb, code.Service, "still advertised")

		pnb := &fake.Neighbours{}
		pcode := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
		pshowing := show(ctx, pnb, pcode, loopback)
		waitAdvertised(t, pnb, pcode.Service)
		p := port(t, pnb, pcode.Service)
		for range 3 {
			probe, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
			if err != nil {
				t.Fatal(err)
			}
			_ = probe.Close()
		}
		silent, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
		if err != nil {
			t.Fatal(err)
		}
		defer silent.Close()
		sender, err := Scan(ctx, pnb, pcode, loopback)
		if err != nil {
			t.Fatal(err)
		}
		defer sender.Close()
		r := wait.Recv(t, "the showing's end", pshowing)
		if r.err != nil {
			t.Fatal(r.err)
		}
		defer r.c.Close()
		if err := r.c.SendHello(ctx, adapter.Hello{Device: "New Mac"}); err != nil {
			t.Fatal(err)
		}
		if name, err := sender.ReceiveHello(ctx, 0); err != nil || name.Device != "New Mac" {
			t.Fatalf("%q %v", name.Device, err)
		}

		if _, err := Show(ctx, nil, code, loopback); !errors.Is(err, platform.ErrNoNeighbours) {
			t.Errorf("show: %v", err)
		}
		if _, err := Scan(ctx, nil, code, loopback); !errors.Is(err, platform.ErrNoNeighbours) {
			t.Errorf("scan: %v", err)
		}
		if _, err := Show(ctx, &fake.Neighbours{Err: io.ErrUnexpectedEOF}, code, loopback); !errors.Is(err, platform.ErrNoNeighbours) {
			t.Errorf("show on a broken network: %v", err)
		}
		hnb := &fake.Neighbours{}
		hcode := adapter.GeneratePairingCode(adapter.RoleReceives, "x")
		ho, htimers := timedByHand(loopback)
		ho.Times.Handshake = time.Hour
		hshowing := show(ctx, hnb, hcode, ho)
		waitAdvertised(t, hnb, hcode.Service)
		found, err := hnb.Browse(wait.Context(t), hcode.Service)
		if err != nil {
			t.Fatal(err)
		}
		n := wait.Recv(t, "the advertised device", found)
		quiet, err := adapter.Dial(ctx, n.Host, n.Port, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer quiet.Close()
		if _, err := quiet.Write([]byte{0x00}); err != nil {
			t.Fatal(err)
		}
		htimers.runOut(t, time.Hour)
		if r := wait.Recv(t, "the show to end", hshowing); !errors.Is(r.err, ErrSpent) {
			t.Errorf("a device that never shakes hands: %v", r.err)
		}
	}) {
		return
	}

	if !t.Run("an address that does not answer or refuses does not hold the scan up, and a late connection is closed without a word", func(t *testing.T) {
		code := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
		nb := &fake.Neighbours{Planted: []platform.Neighbour{{Name: code.Service, Host: "192.0.2.1", Port: 50_001}}}
		showing := show(ctx, nb, code, loopback)
		waitAdvertised(t, nb, code.Service)
		o := loopback
		o.FindWithin = 2 * wait.Limit
		dialled := make(chan struct{}, 1)
		o.dial = stalling("192.0.2.1", dialled)
		armed, fire := make(chan struct{}, maxAddresses), make(chan time.Time, 1)
		o.step = handSteps(armed, fire)
		scanned := make(chan error, 1)
		var sender *adapter.Channel
		go func() {
			var err error
			sender, err = Scan(ctx, nb, code, o)
			scanned <- err
		}()
		wait.Recv(t, "the address that does not answer dialled", dialled)
		wait.Recv(t, "the scan waiting its step on it", armed)
		fire <- time.Now()
		if err := wait.Recv(t, "the scan's end", scanned); err != nil {
			t.Fatal(err)
		}
		defer sender.Close()
		r := wait.Recv(t, "the showing's end", showing)
		if r.err != nil {
			t.Fatal(r.err)
		}
		r.c.Close()

		rcode := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
		closed, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		refused := closed.Addr().(*net.TCPAddr).Port
		_ = closed.Close()
		rnb := &fake.Neighbours{Planted: []platform.Neighbour{{Name: rcode.Service, Host: "127.0.0.1", Port: refused}}}
		rshowing := show(ctx, rnb, rcode, loopback)
		waitAdvertised(t, rnb, rcode.Service)
		ro := loopback
		ro.FindWithin = 2 * wait.Limit
		ro.step = handSteps(make(chan struct{}, maxAddresses), nil)
		var rsender *adapter.Channel
		wait.Returns(t, "the scan past the refusing address", func() {
			var err error
			rsender, err = Scan(ctx, rnb, rcode, ro)
			if err != nil {
				t.Error(err)
			}
		})
		if rsender == nil {
			t.FailNow()
		}
		defer rsender.Close()
		if r := wait.Recv(t, "the showing's end", rshowing); r.err != nil {
			t.Fatal(r.err)
		} else {
			r.c.Close()
		}

		lcode := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
		other, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		otherPort := other.Addr().(*net.TCPAddr).Port
		heard := make(chan []byte, 1)
		go func() {
			conn, err := other.Accept()
			if err != nil {
				heard <- nil
				return
			}
			defer conn.Close()
			b, _ := io.ReadAll(conn)
			heard <- b
		}()
		lnb := &fake.Neighbours{Planted: []platform.Neighbour{{Name: lcode.Service, Host: "192.0.2.1", Port: otherPort}}}
		lshowing := show(ctx, lnb, lcode, loopback)
		waitAdvertised(t, lnb, lcode.Service)
		lo := loopback
		lo.FindWithin = 2 * wait.Limit
		ldialled, late := make(chan struct{}, 1), make(chan struct{})
		lo.dial = func(c context.Context, h string, p int, within time.Duration) (adapter.Stream, error) {
			if h != "192.0.2.1" {
				return adapter.Dial(c, h, p, within)
			}
			ldialled <- struct{}{}
			wait.Recv(t, "the late address released", late)
			return adapter.Dial(ctx, "127.0.0.1", p, wait.Limit)
		}
		larmed, lfire := make(chan struct{}, maxAddresses), make(chan time.Time, 1)
		lo.step = handSteps(larmed, lfire)
		lscanned := make(chan error, 1)
		var lsender *adapter.Channel
		go func() {
			var err error
			lsender, err = Scan(ctx, lnb, lcode, lo)
			lscanned <- err
		}()
		wait.Recv(t, "the late address dialled", ldialled)
		wait.Recv(t, "the scan waiting its step on it", larmed)
		lfire <- time.Now()
		if err := wait.Recv(t, "the scan's end", lscanned); err != nil {
			close(late)
			t.Fatal(err)
		}
		defer lsender.Close()
		close(late)
		if r := wait.Recv(t, "the showing's end", lshowing); r.err != nil {
			t.Fatal(r.err)
		} else {
			r.c.Close()
		}
		if got := wait.Recv(t, "the late connection closed", heard); len(got) != 0 {
			t.Errorf("the other address was sent %d octets", len(got))
		}
	}) {
		return
	}

	if !t.Run("a pair moves the setup either way, tells its steps, and an owner stopping, a sender saying no, a device leaving or cancelling brings nothing", func(t *testing.T) {
		for _, showerSends := range []bool{false, true} {
			nb := &fake.Neighbours{}
			from, to := sender(t), newDevice(t)
			sending := Pairing{Exchange: from.exchange(), Neighbours: nb, Options: loopback}
			receiving := Pairing{Exchange: to.exchange(), Neighbours: nb, Options: loopback}
			receiving.Exchange.Device = "New Mac"
			senderAsks, receiverAsks := &scripted{}, &scripted{}
			var sent, received Paired
			var sendErr, receiveErr error
			if showerSends {
				sent, received, sendErr, receiveErr = pairBoth(t, sending, receiving, true, senderAsks, receiverAsks)
			} else {
				received, sent, receiveErr, sendErr = pairBoth(t, receiving, sending, false, receiverAsks, senderAsks)
			}
			if sendErr != nil || receiveErr != nil {
				t.Fatalf("shower sends %v: %v, %v", showerSends, sendErr, receiveErr)
			}
			if !sent.Sent || !sent.Restored || sent.Device != "New Mac" || received.Sent || received.Device != "Test phone" ||
				!slices.Contains(received.Report.Added, accountItem("pat@example.org")) || len(accountsOf(t, to.store)) != 1 ||
				len(receiverAsks.asked) != 1 || receiverAsks.asked[0].Source != SourceDevice ||
				len(senderAsks.asked) != 1 || senderAsks.asked[0].Kind != QuestionSend || senderAsks.asked[0].Device != "New Mac" {
				t.Errorf("shower sends %v: sent %+v, received %+v, asked %+v and %+v", showerSends, sent, received, receiverAsks.asked, senderAsks.asked)
			}
		}

		// No sign-in token is passed on: the account signed in with OAuth is signed in to again.
		cloudFrom, cloudTo := newAccountsSender(t), newDevice(t)
		tokenNet := &fake.Neighbours{}
		moved, _, rerr, serr := pairBoth(t, Pairing{Exchange: cloudTo.exchange(), Neighbours: tokenNet, Options: loopback},
			Pairing{Exchange: cloudFrom.exchange(), Neighbours: tokenNet, Options: loopback}, false, &scripted{}, &scripted{})
		if rerr != nil || serr != nil {
			t.Fatal(rerr, serr)
		}
		if token := secretOf(t, cloudTo.secrets, accounts.RefreshKey(cloudFrom.oauth.ID)); token != "" ||
			!reflect.DeepEqual(moved.Report.SignInAgain, []Item{accountItem("olle@example.org")}) {
			t.Errorf("a token moved: %q, to sign in %+v", token, moved.Report.SignInAgain)
		}

		nb := &fake.Neighbours{}
		shownSteps, scannedSteps := &steps{}, &steps{}
		receiving := Pairing{Exchange: newDevice(t).exchange(), Neighbours: nb, Options: loopback, Step: shownSteps.tell}
		receiving.Exchange.Device = "New phone"
		sending := Pairing{Exchange: sender(t).exchange(), Neighbours: nb, Options: loopback, Step: scannedSteps.tell}
		if _, _, rerr, serr := pairBoth(t, receiving, sending, false, &scripted{}, &scripted{}); rerr != nil || serr != nil {
			t.Fatal(rerr, serr)
		}
		if got := shownSteps.all(); !slices.Equal(got, []Step{{Name: StepConnected}}) {
			t.Errorf("the showing side told %+v", got)
		}
		seen := scannedSteps.all()
		names := make([]StepName, 0, len(seen))
		for _, s := range seen {
			names = append(names, s.Name)
		}
		if !slices.Equal(names, []StepName{StepFinding, StepConnected, StepConfirm, StepSent}) || seen[0].Device != "New phone" ||
			len(seen[2].Code) != 6 || strings.Trim(seen[2].Code, "0123456789") != "" {
			t.Errorf("the scanning side told %+v", seen)
		}

		// A code typed wrong ends the move before the sending owner is asked anything: nothing goes.
		wrongTo := newDevice(t)
		nb = &fake.Neighbours{}
		wrongSender := Pairing{Exchange: sender(t).exchange(), Neighbours: nb, Options: loopback}
		wrongAsks := &scripted{}
		mistyped := typing(t, &wrongSender, &scripted{}, func(code string) string {
			if code[0] == '9' {
				return "0" + code[1:]
			}
			return "9" + code[1:]
		})
		received, sent, receiveErr, sendErr := pairBothAsIs(t, Pairing{Exchange: wrongTo.exchange(), Neighbours: nb, Options: loopback},
			wrongSender, false, mistyped, wrongAsks)
		if !errors.Is(sendErr, ErrWrongCode) || sent.Restored || !errors.Is(receiveErr, ErrWrongCode) ||
			received.Report.ChangedAnything() || len(accountsOf(t, wrongTo.store)) != 0 || wrongAsks.count() != 0 {
			t.Errorf("a wrong code: %+v %v %+v %v, sender asked %d", sent, sendErr, received, receiveErr, wrongAsks.count())
		}

		// A part taking part in the move: its hello data reaches its namesake on the sending side
		// before the setup is made, a part the receiver lacks hears nothing, done is told once, and
		// an account it fixes comes whatever the list's answer.
		sendLog, receiveLog := &orderLog{}, &orderLog{}
		fixedTo := newDevice(t)
		nb = &fake.Neighbours{}
		fixingSender := Pairing{Exchange: sender(t).exchange(pairingPart{name: "pairing", log: sendLog},
			pairingPart{name: "other", log: sendLog}), Neighbours: nb, Options: loopback}
		fixingReceiver := Pairing{Exchange: fixedTo.exchange(pairingPart{name: "pairing", hello: `{"id":"e"}`,
			fixed: []string{"pat@example.org"}, log: receiveLog}), Neighbours: nb, Options: loopback}
		leaving := &scripted{leaveOff: []string{"pat@example.org"}}
		if _, _, rerr, serr := pairBoth(t, fixingReceiver, fixingSender, false, leaving, &scripted{}); rerr != nil || serr != nil {
			t.Fatal(rerr, serr)
		}
		if got := sendLog.all(); !slices.Equal(got, []string{"other: received ", `pairing: received {"id":"e"}`,
			"other: export", "pairing: export", "other: delivered true nil", "pairing: delivered true nil"}) {
			t.Errorf("the sending side's parts heard %q", got)
		}
		if !slices.Contains(receiveLog.all(), "pairing: brought") {
			t.Errorf("the receiving side's part heard %q", receiveLog.all())
		}
		if len(accountsOf(t, fixedTo.store)) != 1 || len(leaving.asked) == 0 ||
			!slices.Equal(leaving.asked[0].Fixed, []string{"pat@example.org"}) {
			t.Errorf("a fixed account: %d accounts, asked %+v", len(accountsOf(t, fixedTo.store)), leaving.asked)
		}

		// A part's offer reaches its namesake's hello, with the channel both sides are on.
		offering, offered := &orderLog{}, &orderLog{}
		nb = &fake.Neighbours{}
		big := `{"link":"` + strings.Repeat("a", 200*1024) + `"}`
		if _, _, rerr, serr := pairBoth(t,
			Pairing{Exchange: newDevice(t).exchange(pairingPart{name: "pairing", log: offered}), Neighbours: nb, Options: loopback},
			Pairing{Exchange: sender(t).exchange(pairingPart{name: "pairing", offer: big, log: offering}), Neighbours: nb, Options: loopback},
			false, &scripted{}, &scripted{}); rerr != nil || serr != nil {
			t.Fatal(rerr, serr)
		}
		made, atHello := offering.all(), offered.all()
		if len(made) == 0 || len(atHello) == 0 || made[0] != atHello[0] || strings.HasSuffix(made[0], "bound ") ||
			!strings.HasPrefix(made[0], fmt.Sprintf("pairing: offered %d bound ", len(big))) {
			t.Errorf("offered %.60q, the hello heard %.60q", made, atHello)
		}

		// A part that refuses at its offer, its hello or what it receives ends the move with nothing
		// sent: the refusing side says why, the other hears a stop.
		for _, hook := range []string{"offer", "hello", "received"} {
			sendLog := &orderLog{}
			sendPart := pairingPart{name: "pairing", log: sendLog}
			receivePart := pairingPart{name: "pairing", hello: `{"id":"e"}`, log: &orderLog{}}
			if hook == "hello" {
				receivePart.fails = hook
			} else {
				sendPart.fails = hook
			}
			to := newDevice(t)
			nb := &fake.Neighbours{}
			_, _, rerr, serr := pairBoth(t,
				Pairing{Exchange: to.exchange(receivePart), Neighbours: nb, Options: loopback},
				Pairing{Exchange: sender(t).exchange(sendPart), Neighbours: nb, Options: loopback},
				false, &scripted{}, &scripted{})
			refused, heard := serr, rerr
			if hook == "hello" {
				refused, heard = rerr, serr
			}
			if !errors.Is(refused, errPart) || !errors.Is(heard, ErrStopped) || len(accountsOf(t, to.store)) != 0 ||
				slices.Contains(sendLog.all(), "pairing: export") {
				t.Errorf("a refusal at %s: sending %v, receiving %v, sending parts heard %q", hook, serr, rerr, sendLog.all())
			}
		}

		// An account a part names for a sign-in, brought without one: the receiving side asks for its
		// sign-in to be approved on the sending side, which opens the page; the sending side's parts
		// hear how it went, and the receiving side says how the account got its sign-in.
		page := Approval{URI: "https://auth.example.org/device?user_code=WDJB-MJHT", UserCode: "WDJB-MJHT", ExpiresIn: 600}
		declined := errors.New("declined on the page")
		for _, c := range []struct {
			name        string
			signIn      func(approve func(Approval) error) error
			want        string
			delivered   string
			approvePage bool
		}{
			{"approved", func(approve func(Approval) error) error { return approve(page) }, SignInDeviceGrant, "pairing: delivered true true", true},
			{"declined", func(approve func(Approval) error) error { _ = approve(page); return declined }, SignInDeviceGrantFallback, "pairing: delivered true false", true},
			{"no such sign-in", func(func(Approval) error) error { return ErrNoDeviceSignIn }, SignInDeviceGrantFallback, "pairing: delivered true nil", false},
			{"copied", func(func(Approval) error) error { return ErrSignInNotNeeded }, SignInCopied, "pairing: delivered true nil", false},
		} {
			sendLog := &orderLog{}
			nb := &fake.Neighbours{}
			sendSteps, receiveSteps := &steps{}, &steps{}
			s := Pairing{Exchange: sender(t).exchange(pairingPart{name: "pairing", log: sendLog}), Neighbours: nb, Options: loopback,
				Step: sendSteps.tell}
			r := Pairing{Exchange: newDevice(t).exchange(pairingPart{name: "pairing", signIn: []string{"pat@example.org"}, log: &orderLog{}}),
				Neighbours: nb, Options: loopback, Step: receiveSteps.tell}
			signIn := c.signIn
			r.Exchange.SignIn = func(_ context.Context, address string, approve func(Approval) error) error {
				if address != "pat@example.org" {
					t.Errorf("%s: a sign-in for %s", c.name, address)
				}
				return signIn(approve)
			}
			received, _, rerr, serr := pairBoth(t, r, s, false, &scripted{}, &scripted{})
			if rerr != nil || serr != nil || received.SignIn != c.want || !slices.Contains(sendLog.all(), c.delivered) {
				t.Errorf("%s: %v %v, sign-in %q, sending parts heard %q", c.name, rerr, serr, received.SignIn, sendLog.all())
			}
			opened := slices.ContainsFunc(sendSteps.all(), func(s Step) bool {
				return s.Name == StepApprove && s.URI == page.URI && s.UserCode == page.UserCode && s.Account == "pat@example.org"
			})
			waited := slices.ContainsFunc(receiveSteps.all(), func(s Step) bool { return s.Name == StepApproving })
			if opened != c.approvePage || waited != c.approvePage {
				t.Errorf("%s: the page opened %v, the receiver waited %v", c.name, opened, waited)
			}
		}

		stop := errors.New("stopped by the owner")
		to := newDevice(t)
		nb = &fake.Neighbours{}
		s1 := Pairing{Exchange: sender(t).exchange(), Neighbours: nb, Options: loopback}
		r1 := Pairing{Exchange: to.exchange(), Neighbours: nb, Options: loopback}
		received, sent, receiveErr, sendErr = pairBoth(t, r1, s1, false, refusing{stop}, &scripted{})
		if !errors.Is(receiveErr, stop) || received.Report.ChangedAnything() || len(accountsOf(t, to.store)) != 0 || (sendErr == nil && sent.Restored) {
			t.Errorf("the owner stopping: %+v %v %+v %v", received, receiveErr, sent, sendErr)
		}
		no := errors.New("no from the sending owner")
		to2 := newDevice(t)
		nb = &fake.Neighbours{}
		receiverAsks := &scripted{}
		received, sent, receiveErr, sendErr = pairBoth(t, Pairing{Exchange: to2.exchange(), Neighbours: nb, Options: loopback},
			Pairing{Exchange: sender(t).exchange(), Neighbours: nb, Options: loopback}, false, receiverAsks, refusing{no})
		if !errors.Is(sendErr, no) || sent.Restored || !errors.Is(receiveErr, ErrStopped) || received.Report.ChangedAnything() || len(accountsOf(t, to2.store)) != 0 || len(receiverAsks.asked) != 0 {
			t.Errorf("the sender saying no: %+v %v %+v %v", sent, sendErr, received, receiveErr)
		}

		to3 := newDevice(t)
		nb = &fake.Neighbours{}
		rec := Pairing{Exchange: to3.exchange(), Neighbours: nb, Options: loopback}
		snd := Pairing{Exchange: sender(t).exchange(), Neighbours: nb, Options: loopback}
		codes := make(chan string, 1)
		out := make(chan paired, 1)
		recAsks := typing(t, &snd, &scripted{}, nil)
		go func() {
			p, err := rec.Pair(ctx, "", false, func(code string) error { codes <- code; return nil }, recAsks)
			out <- paired{p, err}
		}()
		senderCtx, cancel := context.WithCancel(ctx)
		sendAsks := signalling{asked: make(chan struct{})}
		sentTo := make(chan error, 1)
		go func() {
			_, err := snd.Pair(senderCtx, wait.Recv(t, "the code", codes), true, nil, sendAsks)
			sentTo <- err
		}()
		wait.Recv(t, "the sender asked", sendAsks.asked)
		cancel()
		if err := wait.Recv(t, "the sender's end", sentTo); err == nil {
			t.Error("the cancelled send ended well")
		}
		got := wait.Recv(t, "the receiver's end", out)
		if !errors.Is(got.err, ErrStopped) || got.p.Report.ChangedAnything() || len(accountsOf(t, to3.store)) != 0 {
			t.Errorf("the other device left: %v, brought here %+v", got.err, got.p.Report)
		}

		p := Pairing{Exchange: newDevice(t).exchange(), Neighbours: &fake.Neighbours{}, Options: loopback}
		if _, err := p.Pair(ctx, "OWSETUP:nonsense", false, nil, &scripted{}); !errors.Is(err, ErrNotACode) {
			t.Errorf("not a code: %v", err)
		}
		for _, role := range []adapter.Role{adapter.RoleSends, adapter.RoleReceives} {
			c := adapter.GeneratePairingCode(role, "Other").Text()
			if _, err := p.Pair(ctx, c, role == adapter.RoleSends, nil, &scripted{}); !errors.Is(err, ErrNotThisWay) {
				t.Errorf("role %v: %v", role, err)
			}
		}
		newer := adapter.GeneratePairingCode(adapter.RoleReceives, "Other")
		newer.Version = adapter.PairingCodeVersion + 1
		if _, err := p.Pair(ctx, newer.Text(), true, nil, &scripted{}); !errors.Is(err, ErrNewerCode) {
			t.Errorf("newer: %v", err)
		}
		older := adapter.GeneratePairingCode(adapter.RoleReceives, "Other").Binary()
		older[0] = 1
		olderText := "OWSETUP:" + base64.RawURLEncoding.EncodeToString(older)
		if _, err := p.Pair(ctx, olderText, true, nil, &scripted{}); !errors.Is(err, ErrOlderCode) {
			t.Errorf("older: %v", err)
		}
		p.Neighbours = nil
		if _, err := p.Pair(ctx, "", false, func(string) error { return nil }, &scripted{}); !errors.Is(err, ErrNoNeighbours) {
			t.Errorf("no neighbours: %v", err)
		}
		p.Neighbours = &fake.Neighbours{}
		unseen := errors.New("no one to show it to")
		if _, err := p.Pair(ctx, "", false, func(string) error { return unseen }, &scripted{}); !errors.Is(err, unseen) {
			t.Errorf("unseen: %v", err)
		}
	}) {
		return
	}
}
