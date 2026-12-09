// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"errors"
	"slices"
	"testing"

	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/platform/fake"
)

type paired struct {
	p   Paired
	err error
}

// pairBoth runs the side that shows a code (sends or not) and the side that types it in, over one
// network, and answers both outcomes.
func pairBoth(t *testing.T, shower, scanner Pairing, sends bool, showerAsks, scannerAsks Asker) (Paired, Paired, error, error) {
	t.Helper()
	ctx := context.Background()
	codes := make(chan string, 1)
	out := make(chan paired, 1)
	go func() {
		p, err := shower.Pair(ctx, "", sends, func(code string) error { codes <- code; return nil }, showerAsks)
		out <- paired{p, err}
	}()
	code := <-codes
	p, err := scanner.Pair(ctx, code, !sends, func(string) error { t.Error("the scanning side showed a code"); return nil }, scannerAsks)
	shown := <-out
	return shown.p, p, shown.err, err
}

// A move runs either way: the side that shows a code receives, or sends when told; the other
// types the code in and does the rest. The sending side asks its owner once, naming the receiving
// device and what it would send; the receiving side asks its owner about what comes.
func TestAPairMovesTheSetupEitherWay(t *testing.T) {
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
		if !sent.Sent || !sent.Restored || sent.Device != "New Mac" || received.Sent || received.Device != "Test phone" {
			t.Errorf("shower sends %v: sent %+v, received %+v", showerSends, sent, received)
		}
		if !slices.Contains(received.Report.Added, accountItem("pat@example.org")) || len(accountsOf(t, to.store)) != 1 {
			t.Errorf("shower sends %v: report %+v", showerSends, received.Report)
		}
		if len(receiverAsks.asked) != 1 || receiverAsks.asked[0].Source != SourceDevice {
			t.Errorf("shower sends %v: receiver asked %+v", showerSends, receiverAsks.asked)
		}
		if len(senderAsks.asked) != 1 || senderAsks.asked[0].Kind != QuestionSend || senderAsks.asked[0].Device != "New Mac" ||
			!slices.Contains(senderAsks.asked[0].Items, accountItem("pat@example.org")) {
			t.Errorf("shower sends %v: sender asked %+v", showerSends, senderAsks.asked)
		}
	}
}

// The owner stopping at a question brings nothing here, and the sending side learns that nothing
// was restored.
func TestTheOwnerStoppingBringsNothing(t *testing.T) {
	nb := &fake.Neighbours{}
	to := newDevice(t)
	sending := Pairing{Exchange: sender(t).exchange(), Neighbours: nb, Options: loopback}
	receiving := Pairing{Exchange: to.exchange(), Neighbours: nb, Options: loopback}
	stop := errors.New("stopped by the owner")
	received, sent, receiveErr, sendErr := pairBoth(t, receiving, sending, false, refusing{stop}, &scripted{})
	if !errors.Is(receiveErr, stop) || received.Report.ChangedAnything() || len(accountsOf(t, to.store)) != 0 {
		t.Errorf("receiver %+v %v", received, receiveErr)
	}
	if sendErr == nil && sent.Restored {
		t.Errorf("sender %+v", sent)
	}
}

// The sending side's owner saying no sends nothing: the receiving side is stopped and brings
// nothing here, and its owner is never asked.
func TestTheSendersNoSendsNothing(t *testing.T) {
	nb := &fake.Neighbours{}
	to := newDevice(t)
	sending := Pairing{Exchange: sender(t).exchange(), Neighbours: nb, Options: loopback}
	receiving := Pairing{Exchange: to.exchange(), Neighbours: nb, Options: loopback}
	no := errors.New("no from the sending owner")
	receiverAsks := &scripted{}
	received, sent, receiveErr, sendErr := pairBoth(t, receiving, sending, false, receiverAsks, refusing{no})
	if !errors.Is(sendErr, no) || sent.Restored {
		t.Errorf("sender %+v %v", sent, sendErr)
	}
	if !errors.Is(receiveErr, ErrStopped) || received.Report.ChangedAnything() || len(accountsOf(t, to.store)) != 0 {
		t.Errorf("receiver %+v %v", received, receiveErr)
	}
	if len(receiverAsks.asked) != 0 {
		t.Errorf("the receiving owner was asked %+v", receiverAsks.asked)
	}
}

// signalling is an asker that says when it is asked, then waits until the question is withdrawn.
type signalling struct{ asked chan struct{} }

func (s signalling) Ask(ctx context.Context, _ Question) (Answer, error) {
	close(s.asked)
	<-ctx.Done()
	return Answer{}, ctx.Err()
}

// The other device leaving while the receiving owner is asked ends the move with why it ended
// (it stopped or the connection was lost), and nothing is brought here.
func TestTheOtherDeviceLeavingDuringAQuestionBringsNothing(t *testing.T) {
	nb := &fake.Neighbours{}
	to := newDevice(t)
	sending := Pairing{Exchange: sender(t).exchange(), Neighbours: nb, Options: loopback}
	receiving := Pairing{Exchange: to.exchange(), Neighbours: nb, Options: loopback}
	codes := make(chan string, 1)
	out := make(chan paired, 1)
	asked := signalling{asked: make(chan struct{})}
	go func() {
		p, err := receiving.Pair(context.Background(), "", false, func(code string) error { codes <- code; return nil }, asked)
		out <- paired{p, err}
	}()
	senderCtx, leave := context.WithCancel(context.Background())
	defer leave()
	go func() { _, _ = sending.Pair(senderCtx, <-codes, true, nil, &scripted{}) }()
	<-asked.asked
	leave()
	got := <-out
	if !errors.Is(got.err, ErrStopped) && !errors.Is(got.err, ErrConnectionLost) {
		t.Errorf("ended with %v", got.err)
	}
	if got.p.Report.ChangedAnything() || len(accountsOf(t, to.store)) != 0 {
		t.Errorf("brought here %+v", got.p.Report)
	}
}

// Not a code, a code used up, or no network discovery is an error before anything moves.
func TestAPairWithoutAWayFails(t *testing.T) {
	p := Pairing{Exchange: newDevice(t).exchange(), Neighbours: &fake.Neighbours{}, Options: loopback}
	if _, err := p.Pair(context.Background(), "OWSETUP:nonsense", false, nil, &scripted{}); !errors.Is(err, ErrNotACode) {
		t.Errorf("not a code: %v", err)
	}
	p.Neighbours = nil
	if _, err := p.Pair(context.Background(), "", false, func(string) error { return nil }, &scripted{}); !errors.Is(err, ErrNoNeighbours) {
		t.Errorf("no neighbours: %v", err)
	}
	// A code the owner cannot be shown is no move.
	p.Neighbours = &fake.Neighbours{}
	unseen := errors.New("no one to show it to")
	if _, err := p.Pair(context.Background(), "", false, func(string) error { return unseen }, &scripted{}); !errors.Is(err, unseen) {
		t.Errorf("unseen: %v", err)
	}
}

// A code that leaves this side the other way than asked (a sending device's code where this side
// sends, a receiving device's where it receives) is refused before anything moves.
func TestACodeForTheOtherWayIsRefused(t *testing.T) {
	p := Pairing{Exchange: newDevice(t).exchange(), Neighbours: &fake.Neighbours{}, Options: loopback}
	for _, role := range []adapter.Role{adapter.RoleSends, adapter.RoleReceives} {
		code := adapter.GeneratePairingCode(role, "Other").Text()
		sends := role == adapter.RoleSends
		if _, err := p.Pair(context.Background(), code, sends, nil, &scripted{}); !errors.Is(err, ErrNotThisWay) {
			t.Errorf("role %v: %v", role, err)
		}
	}
}

type refusing struct{ err error }

func (r refusing) Ask(context.Context, Question) (Answer, error) { return Answer{}, r.err }

// The sending owner cancelling while the send question is up stops the receiving side: it hears
// the stop (ErrStopped), not a dropped connection, and brings nothing here.
func TestTheSenderCancellingAtItsQuestionStopsTheReceiver(t *testing.T) {
	nb := &fake.Neighbours{}
	to := newDevice(t)
	sending := Pairing{Exchange: sender(t).exchange(), Neighbours: nb, Options: loopback}
	receiving := Pairing{Exchange: to.exchange(), Neighbours: nb, Options: loopback}
	codes := make(chan string, 1)
	out := make(chan paired, 1)
	go func() {
		p, err := receiving.Pair(context.Background(), "", false, func(code string) error { codes <- code; return nil }, &scripted{})
		out <- paired{p, err}
	}()
	senderCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	asked := signalling{asked: make(chan struct{})}
	sent := make(chan error, 1)
	go func() {
		_, err := sending.Pair(senderCtx, <-codes, true, nil, asked)
		sent <- err
	}()
	<-asked.asked
	cancel()
	if err := <-sent; err == nil {
		t.Error("the cancelled send ended well")
	}
	got := <-out
	if !errors.Is(got.err, ErrStopped) {
		t.Errorf("the receiver ended with %v", got.err)
	}
	if got.p.Report.ChangedAnything() || len(accountsOf(t, to.store)) != 0 {
		t.Errorf("brought here %+v", got.p.Report)
	}
}
