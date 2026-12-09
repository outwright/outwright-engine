// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"reflect"
	"strconv"
	"testing"
	"time"

	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
)

var loopback = MoveOptions{ListenAddress: "127.0.0.1:0"}

var moved = adapter.Bundle{Version: 1, Created: time.Unix(1_800_000_000, 0).UTC(), Device: "Old phone",
	Parts: map[string]adapter.Part{"accounts": {Version: 1, Title: "Accounts", Content: []byte(`{"accounts":[]}`)}}}

type shown struct {
	c   *adapter.Channel
	err error
}

func show(ctx context.Context, nb platform.Neighbours, code adapter.PairingCode, o MoveOptions) chan shown {
	out := make(chan shown, 1)
	go func() {
		c, err := Show(ctx, nb, code, o)
		out <- shown{c, err}
	}()
	return out
}

// waitAdvertised waits until the showing device is on the (fake) network.
func waitAdvertised(t *testing.T, nb *fake.Neighbours, service string) {
	t.Helper()
	wait.Until(t, "the code advertised", func() bool { return nb.Advertised(service) })
}

// waitGone waits until service is no longer advertised; the fake drops an advertisement just
// after its context ends.
func waitGone(t *testing.T, nb *fake.Neighbours, service string, what string) {
	t.Helper()
	wait.Until(t, what, func() bool { return !nb.Advertised(service) })
}

// The receiving device shows the code; the sending one scans it, finds it through the neighbours
// and moves the setup.
func TestAMoveRunsBetweenTwoEndsThroughTheNeighbours(t *testing.T) {
	nb := &fake.Neighbours{}
	ctx := context.Background()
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
	r := <-showing
	if r.err != nil {
		t.Fatal(r.err)
	}
	receiver := r.c
	defer receiver.Close()
	waitGone(t, nb, code.Service, "still advertised once the device connected")
	if err := receiver.SendHello(ctx, "New Mac"); err != nil {
		t.Fatal(err)
	}
	if name, err := sender.ReceiveHello(ctx); err != nil || name != "New Mac" {
		t.Fatalf("%q %v", name, err)
	}
	if err := sender.SendBundle(ctx, moved); err != nil {
		t.Fatal(err)
	}
	if b, err := receiver.ReceiveBundle(ctx); err != nil || !reflect.DeepEqual(b, moved) {
		t.Fatalf("%+v %v", b, err)
	}
	if err := receiver.SendDone(ctx, true); err != nil {
		t.Fatal(err)
	}
	if restored, err := sender.ReceiveDone(ctx); err != nil || !restored {
		t.Errorf("%v %v", restored, err)
	}
}

// An attacker on the network answering the browse first does not hold the code: the handshake fails,
// nothing is sent, the code is used up, and the real device is never reached.
func TestAnAttackerAnsweringTheBrowseFirstGetsNothing(t *testing.T) {
	code := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
	attacker, err := adapter.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	heard := make(chan []byte, 1)
	go func() {
		s, err := attacker.Accept(context.Background(), 10*time.Second)
		if err != nil {
			heard <- nil
			return
		}
		// It knows the service and the name from the network, never the secret.
		guess := code
		guess.Secret = adapter.GeneratePairingCode(adapter.RoleReceives, "x").Secret
		_, _ = adapter.Connect(context.Background(), &recording{Stream: s, got: heard}, guess, false, adapter.Times{})
	}()
	nb := &fake.Neighbours{Planted: []platform.Neighbour{{Name: code.Service, Host: "127.0.0.1", Port: attacker.Port()}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	showing := show(ctx, nb, code, loopback)
	waitAdvertised(t, nb, code.Service)

	if _, err := Scan(context.Background(), nb, code, loopback); !errors.Is(err, adapter.ErrHandshakeFailed) {
		t.Fatalf("scan: %v", err)
	}
	// The attacker heard the first handshake message and nothing more.
	if got := <-heard; len(got) != 2+48 {
		t.Errorf("the attacker read %d octets", len(got))
	}
	select {
	case r := <-showing:
		t.Fatalf("the real device was reached: %v", r.err)
	default:
	}
	// The scan is over: a real device it reached would have ended its showing with that, not with
	// the cancel.
	cancel()
	if r := wait.Recv(t, "the showing's end", showing); !errors.Is(r.err, adapter.ErrConnectionLost) {
		t.Errorf("show: %v", r.err)
	}
}

// recording is a stream that keeps what was read from it, and hands it on when closed.
type recording struct {
	adapter.Stream
	read []byte
	got  chan []byte
}

func (r *recording) Read(b []byte) (int, error) {
	n, err := r.Stream.Read(b)
	r.read = append(r.read, b[:n]...)
	return n, err
}

func (r *recording) Close() error {
	select {
	case r.got <- r.read:
	default:
	}
	return r.Stream.Close()
}

// A code typed into the wrong device: the handshake fails on both sides and the showing device's code
// is used up, no longer advertised.
func TestAWrongCodeUsesTheCodeUp(t *testing.T) {
	nb := &fake.Neighbours{}
	ctx := context.Background()
	code := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
	showing := show(ctx, nb, code, loopback)
	waitAdvertised(t, nb, code.Service)
	wrong := code
	wrong.Secret = adapter.GeneratePairingCode(adapter.RoleReceives, "x").Secret
	if _, err := Scan(ctx, nb, wrong, loopback); !errors.Is(err, adapter.ErrHandshakeFailed) {
		t.Errorf("scan: %v", err)
	}
	if r := <-showing; !errors.Is(r.err, adapter.ErrHandshakeFailed) {
		t.Errorf("show: %v", r.err)
	}
	waitGone(t, nb, code.Service, "a used code is still advertised")
}

func TestNothingFoundTimesOut(t *testing.T) {
	code := adapter.GeneratePairingCode(adapter.RoleReceives, "x")
	o := loopback
	o.FindWithin = 100 * time.Millisecond
	if _, err := Scan(context.Background(), &fake.Neighbours{}, code, o); !errors.Is(err, adapter.ErrTimedOut) {
		t.Errorf("got %v", err)
	}
}

func TestACodeNobodyScansRunsOut(t *testing.T) {
	nb := &fake.Neighbours{}
	code := adapter.GeneratePairingCode(adapter.RoleReceives, "x")
	o := loopback
	o.CodeLife = 100 * time.Millisecond
	if _, err := Show(context.Background(), nb, code, o); !errors.Is(err, adapter.ErrTimedOut) {
		t.Errorf("got %v", err)
	}
	waitGone(t, nb, code.Service, "still advertised")
}

func TestWithoutNeighboursThereIsNoMove(t *testing.T) {
	code := adapter.GeneratePairingCode(adapter.RoleReceives, "x")
	if _, err := Show(context.Background(), nil, code, loopback); !errors.Is(err, platform.ErrNoNeighbours) {
		t.Errorf("show: %v", err)
	}
	if _, err := Scan(context.Background(), nil, code, loopback); !errors.Is(err, platform.ErrNoNeighbours) {
		t.Errorf("scan: %v", err)
	}
	broken := &fake.Neighbours{Err: io.ErrUnexpectedEOF}
	if _, err := Show(context.Background(), broken, code, loopback); !errors.Is(err, platform.ErrNoNeighbours) {
		t.Errorf("show on a broken network: %v", err)
	}
}

// A connection that opens and closes without a word before the device that scanned the code
// connects (the other device looking the service up, a port scan) leaves the code shown: the move
// still runs with the real one.
func TestAProbeBeforeTheScanLeavesTheCodeShown(t *testing.T) {
	nb := &fake.Neighbours{}
	ctx := context.Background()
	code := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
	showing := show(ctx, nb, code, loopback)
	waitAdvertised(t, nb, code.Service)
	port := advertisedPort(t, nb, code.Service)
	for range 3 {
		probe, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			t.Fatal(err)
		}
		_ = probe.Close()
	}
	// One that stays open and silent does not hold the code either.
	silent, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	sender, err := Scan(ctx, nb, code, loopback)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	r := <-showing
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.c.Close()
	if err := r.c.SendHello(ctx, "New Mac"); err != nil {
		t.Fatal(err)
	}
	if name, err := sender.ReceiveHello(ctx); err != nil || name != "New Mac" {
		t.Fatalf("%q %v", name, err)
	}
}

// A connection that does speak, but not the handshake, uses the code up: a device answered.
func TestAConnectionSendingGarbageUsesTheCodeUp(t *testing.T) {
	nb := &fake.Neighbours{}
	code := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
	showing := show(context.Background(), nb, code, loopback)
	waitAdvertised(t, nb, code.Service)
	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(advertisedPort(t, nb, code.Service))))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write(bytes.Repeat([]byte{0x00, 0x32, 0xAB}, 40)); err != nil {
		t.Fatal(err)
	}
	if r := wait.Recv(t, "the showing device's end", showing); !errors.Is(r.err, adapter.ErrHandshakeFailed) {
		t.Errorf("show: %v", r.err)
	}
	waitGone(t, nb, code.Service, "a used code is still advertised")
}

// advertisedPort is the port service is advertised at, found as the scanning device finds it.
func advertisedPort(t *testing.T, nb *fake.Neighbours, service string) int {
	t.Helper()
	ctx, cancel := context.WithCancel(wait.Context(t))
	defer cancel()
	found, err := nb.Browse(ctx, service)
	if err != nil {
		t.Fatal(err)
	}
	for n := range found {
		return n.Port
	}
	t.Fatal("not found")
	return 0
}

// stalling is a network on which host drops every connection attempt: the dial waits until it is
// given up, and tells dialled when it began. Every other host is dialled for real.
func stalling(host string, dialled chan<- struct{}) func(context.Context, string, int, time.Duration) (adapter.Stream, error) {
	return func(ctx context.Context, h string, port int, within time.Duration) (adapter.Stream, error) {
		if h != host {
			return adapter.Dial(ctx, h, port, within)
		}
		dialled <- struct{}{}
		<-ctx.Done()
		return nil, adapter.ErrTimedOut
	}
}

// handSteps is StepAfter in the test's hands: armed tells each time the scan waits on one, and the
// test fires it by sending on fire.
func handSteps(armed chan<- struct{}, fire <-chan time.Time) func() <-chan time.Time {
	return func() <-chan time.Time {
		armed <- struct{}{}
		return fire
	}
}

// The first address found does not answer (its connection attempts are dropped, as an address on
// another network): the scan goes on to the next one in time, and the move runs.
func TestAnAddressThatDoesNotAnswerDoesNotHoldTheScanUp(t *testing.T) {
	code := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
	nb := &fake.Neighbours{Planted: []platform.Neighbour{{Name: code.Service, Host: "192.0.2.1", Port: 50_001}}}
	ctx := context.Background()
	showing := show(ctx, nb, code, loopback)
	waitAdvertised(t, nb, code.Service)
	o := loopback
	// The scan looks for longer than the test waits: only the step moves it on.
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
	if err := wait.Recv(t, "the scan's end, the first address still dialled", scanned); err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	r := wait.Recv(t, "the showing's end", showing)
	if r.err != nil {
		t.Fatal(r.err)
	}
	r.c.Close()
}

// The first address found refuses the connection: the scan goes on to the next at once.
func TestAnAddressThatRefusesIsPassedAtOnce(t *testing.T) {
	code := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := closed.Addr().(*net.TCPAddr).Port
	_ = closed.Close()
	nb := &fake.Neighbours{Planted: []platform.Neighbour{{Name: code.Service, Host: "127.0.0.1", Port: port}}}
	ctx := context.Background()
	showing := show(ctx, nb, code, loopback)
	waitAdvertised(t, nb, code.Service)
	// The step never fires: the refusal alone moves the scan on.
	o := loopback
	o.FindWithin = 2 * wait.Limit
	armed := make(chan struct{}, maxAddresses)
	o.step = handSteps(armed, nil)
	var sender *adapter.Channel
	wait.Returns(t, "the scan past the refusing address", func() {
		var err error
		sender, err = Scan(ctx, nb, code, o)
		if err != nil {
			t.Error(err)
		}
	})
	if sender == nil {
		t.FailNow()
	}
	defer sender.Close()
	r := wait.Recv(t, "the showing's end", showing)
	if r.err != nil {
		t.Fatal(r.err)
	}
	r.c.Close()
}

// A connection to another address that comes in after the scan took one is closed without a word:
// the code is tried against one device only.
func TestALateConnectionIsClosedWithoutAWord(t *testing.T) {
	code := adapter.GeneratePairingCode(adapter.RoleReceives, "New Mac")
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
	nb := &fake.Neighbours{Planted: []platform.Neighbour{{Name: code.Service, Host: "192.0.2.1", Port: otherPort}}}
	ctx := context.Background()
	showing := show(ctx, nb, code, loopback)
	waitAdvertised(t, nb, code.Service)
	o := loopback
	o.FindWithin = 2 * wait.Limit
	// The first address connects only once the scan has taken another, and then whatever it is
	// told.
	dialled, late := make(chan struct{}, 1), make(chan struct{})
	o.dial = func(ctx context.Context, h string, port int, within time.Duration) (adapter.Stream, error) {
		if h != "192.0.2.1" {
			return adapter.Dial(ctx, h, port, within)
		}
		dialled <- struct{}{}
		<-late
		return adapter.Dial(context.Background(), "127.0.0.1", port, wait.Limit)
	}
	armed, fire := make(chan struct{}, maxAddresses), make(chan time.Time, 1)
	o.step = handSteps(armed, fire)
	scanned := make(chan error, 1)
	var sender *adapter.Channel
	go func() {
		var err error
		sender, err = Scan(ctx, nb, code, o)
		scanned <- err
	}()
	wait.Recv(t, "the late address dialled", dialled)
	wait.Recv(t, "the scan waiting its step on it", armed)
	fire <- time.Now()
	if err := wait.Recv(t, "the scan's end", scanned); err != nil {
		close(late)
		t.Fatal(err)
	}
	defer sender.Close()
	close(late)
	r := wait.Recv(t, "the showing's end", showing)
	if r.err != nil {
		t.Fatal(r.err)
	}
	r.c.Close()
	if got := wait.Recv(t, "the late connection closed", heard); len(got) != 0 {
		t.Errorf("the other address was sent %d octets", len(got))
	}
}
