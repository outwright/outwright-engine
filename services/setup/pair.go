// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/platform"
)

// ErrNotACode is a pairing code typed that is not one this build reads.
var ErrNotACode = errors.New("setup: not a pairing code")

// ErrNewerCode is a pairing code of a newer version than this build reads, as far as its first
// octet says: the owner updates. It is ErrNotACode too, for what this build can read of it.
var ErrNewerCode = fmt.Errorf("%w: of a newer version", ErrNotACode)

// ErrNotThisWay is a pairing code that leaves this side the other way than asked: a sending
// device's code where this side would send, a receiving device's where it would receive.
var ErrNotThisWay = errors.New("setup: the code is for the other way")

// ErrNoNeighbours is a system with no local network discovery: no direct move, the file is the way.
var ErrNoNeighbours = platform.ErrNoNeighbours

// stopTime bounds telling the other device the owner stopped.
const stopTime = 5 * time.Second

// Pairing is this device's side of a direct move: what it makes and brings here, how it finds
// the other device, and the move's bounds.
type Pairing struct {
	Exchange   *Exchange
	Neighbours platform.Neighbours
	Options    MoveOptions
	// Step is told each step of the move as it is reached, for the owner's screen; nil tells
	// nobody.
	Step func(Step)
}

// StepName is a step of a direct move.
type StepName string

// The steps a move tells.
const (
	// StepFinding is the scanning side looking for the device named in the code.
	StepFinding StepName = "finding"
	// StepConnected is the two devices connected, before anything is asked or sent.
	StepConnected StepName = "connected"
	// StepSent is the sending side's setup gone to the other device, which brings it in now.
	StepSent StepName = "sent"
)

// Step is a step of a direct move: its name, and for StepFinding the device the code names
// (cleaned; possibly empty).
type Step struct {
	Name   StepName `json:"step"`
	Device string   `json:"device,omitempty"`
}

func (p Pairing) tell(s Step) {
	if p.Step != nil {
		p.Step(s)
	}
}

// Paired is how a move ended on this side.
type Paired struct {
	// Sent is this side having sent its setup; else it received the other's.
	Sent bool
	// Device is the other device's name as it gave it, cleaned for showing; possibly empty.
	Device string
	// Restored is, on the sending side, whether the other device restored the setup.
	Restored bool
	// Report is, on the receiving side, what was brought here.
	Report Report
}

// Pair runs this side of a direct move. Without code, this side makes a new one and gives its
// text to show, for the owner to scan or type on the other device: it then receives, or sends
// when sends is set. With code (the text the other device shows), this side finds that device
// and does what the code leaves to it, which must be what sends says (else ErrNotThisWay). The receiving side brings the setup here as RunMove does,
// asking a; the other device leaving meanwhile brings nothing here. The sending side asks a once,
// naming the receiving device and what it would send, before anything is made or sent
// (SETUP_FILE.md step 5): a no stops the other device, and the other device leaving meanwhile
// ends the question.
func (p Pairing) Pair(ctx context.Context, code string, sends bool, show func(code string) error, a Asker) (Paired, error) {
	var ch *adapter.Channel
	var err error
	if code = strings.TrimSpace(code); code == "" {
		if p.Neighbours == nil {
			return Paired{}, ErrNoNeighbours
		}
		role := adapter.RoleReceives
		if sends {
			role = adapter.RoleSends
		}
		made := adapter.GeneratePairingCode(role, p.Exchange.Device)
		if err := show(made.Text()); err != nil {
			return Paired{}, err
		}
		ch, err = Show(ctx, p.Neighbours, made, p.Options)
	} else {
		scanned, perr := adapter.ParsePairingCode(code)
		if errors.Is(perr, adapter.ErrUnsupported) {
			return Paired{}, ErrNewerCode
		}
		if perr != nil {
			return Paired{}, ErrNotACode
		}
		if (scanned.Role == adapter.RoleReceives) != sends {
			return Paired{}, ErrNotThisWay
		}
		p.tell(Step{Name: StepFinding, Device: scanned.Device})
		ch, err = Scan(ctx, p.Neighbours, scanned, p.Options)
	}
	if err != nil {
		return Paired{}, err
	}
	defer ch.Close()
	p.tell(Step{Name: StepConnected})
	if sends {
		return p.send(ctx, ch, a)
	}
	return p.receive(ctx, ch, a)
}

type doneResult struct {
	restored bool
	err      error
}

func (p Pairing) send(ctx context.Context, ch *adapter.Channel, a Asker) (Paired, error) {
	device, err := ch.ReceiveHello(ctx)
	if err != nil {
		return Paired{}, err
	}
	out := Paired{Sent: true, Device: device}
	// From here the receiver's next record is waited for, so its stop or a dropped link ends the
	// question at once; the wait is timed only from when the bundle goes.
	asking, stopAsking := context.WithCancel(ctx)
	defer stopAsking()
	done := make(chan doneResult, 1)
	go func() {
		// Not the job's ctx: a cancel must leave the stream open for the stop sent below (the
		// deferred Close still ends this wait).
		restored, err := ch.ReceiveDone(context.WithoutCancel(ctx))
		done <- doneResult{restored, err}
		stopAsking()
	}()
	if _, err := a.Ask(asking, sendQuestion(device, p.Exchange.Items(ctx))); err != nil {
		if ctx.Err() != nil {
			// The owner cancelled: the other device hears the stop.
			stopOther(ch)
			return out, err
		}
		select {
		case d := <-done:
			if d.err == nil {
				// A done before anything was sent is out of order.
				d.err = adapter.ErrMalformed
			}
			return out, d.err
		default:
		}
		stopOther(ch)
		return out, err
	}
	b, _, err := p.Exchange.ExportBundle(ctx)
	if err != nil {
		stopOther(ch)
		return out, err
	}
	if err := ch.SendBundle(ctx, b); err != nil {
		return out, err
	}
	p.tell(Step{Name: StepSent})
	select {
	case d := <-done:
		out.Restored = d.restored
		return out, d.err
	case <-ctx.Done():
		stopOther(ch)
		return out, ctx.Err()
	}
}

func (p Pairing) receive(ctx context.Context, ch *adapter.Channel, a Asker) (Paired, error) {
	if err := ch.SendHello(ctx, p.Exchange.Device); err != nil {
		return Paired{}, err
	}
	b, err := ch.ReceiveBundle(ctx)
	if err != nil {
		if errors.Is(err, adapter.ErrUnsupported) {
			stopOther(ch)
		}
		return Paired{}, err
	}
	out := Paired{Device: b.ShownDevice()}
	// The other device leaving while the owner is asked ends the run with nothing brought here.
	running, stop := context.WithCancel(ctx)
	defer stop()
	left := make(chan error, 1)
	go func() {
		err := ch.UntilLeft(context.WithoutCancel(ctx))
		left <- err
		stop()
	}()
	report, err := p.Exchange.RunMove(running, b, a)
	if err != nil {
		select {
		case why := <-left:
			return out, why
		default:
		}
		stopOther(ch)
		return out, err
	}
	out.Report = report
	// What was brought here stays, whether or not the other device still hears it was.
	_ = ch.SendDone(context.WithoutCancel(ctx), true)
	return out, nil
}

// stopOther tells the other device the move stopped, as far as it still listens.
func stopOther(ch *adapter.Channel) {
	ctx, cancel := context.WithTimeout(context.Background(), stopTime)
	defer cancel()
	_ = ch.SendStop(ctx)
}
