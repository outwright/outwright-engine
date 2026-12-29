// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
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

// ErrOlderCode is a pairing code of an older version than this build pairs with: the owner
// updates the other device. It is ErrNotACode too.
var ErrOlderCode = fmt.Errorf("%w: of an older version", ErrNotACode)

// ErrWrongCode is the confirmation code the other device sent not the one this side showed: the
// move ends with nothing sent.
var ErrWrongCode = errors.New("setup: the code typed on the other device did not match")

// ErrNotThisWay is a pairing code that leaves this side the other way than asked: a sending
// device's code where this side would send, a receiving device's where it would receive.
var ErrNotThisWay = errors.New("setup: the code is for the other way")

// ErrNoNeighbours is a system with no local network discovery: no direct move, the file is the way.
var ErrNoNeighbours = platform.ErrNoNeighbours

// ErrDeviceLimit is a part refusing one more device: the owner's plan allows no more.
var ErrDeviceLimit = errors.New("setup: no more devices can be added without Plus")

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
	// StepApprove is the sending side opening a page for its owner to approve the other device's
	// sign-in to an account (Step.URI, Step.UserCode).
	StepApprove StepName = "approve"
	// StepApproving is the receiving side waiting for its sign-in to be approved on the other device.
	StepApproving StepName = "approving"
	// StepConfirm is the sending side showing the confirmation code for the owner to type on the
	// other device.
	StepConfirm StepName = "confirm"
)

// Step is a step of a direct move: its name, and for StepFinding the device the code names
// (cleaned; possibly empty).
type Step struct {
	Name   StepName `json:"step"`
	Device string   `json:"device,omitempty"`
	// Code is, for StepConfirm, the confirmation code: shown to the owner alone, never kept.
	Code string `json:"code,omitempty"`
	// URI and UserCode are, for StepApprove, the page to open and the code to type there when the
	// page does not carry it.
	URI      string `json:"uri,omitempty"`
	UserCode string `json:"userCode,omitempty"`
	// Account is, for StepApprove, the address of the account the sign-in is for.
	Account string `json:"account,omitempty"`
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
	// SignIn is, on the receiving side, how the accounts a part named for a sign-in got theirs:
	// SignInNone (none named), SignInCopied, SignInDeviceGrant or SignInDeviceGrantFallback.
	SignIn string
}

// How a move's receiving side got the sign-in of the accounts a part named (Paired.SignIn).
const (
	SignInNone                = "none"
	SignInCopied              = "copied"
	SignInDeviceGrant         = "deviceGrant"
	SignInDeviceGrantFallback = "deviceGrantFallback"
)

// Pair runs this side of a direct move. Without code, this side makes a new one and gives its
// text to show, for the owner to scan or type on the other device: it then receives, or sends
// when sends is set. With code (the text the other device shows), this side finds that device
// and does what the code leaves to it, which must be what sends says (else ErrNotThisWay). The receiving side brings the setup here as RunMove does,
// asking a; the other device leaving meanwhile brings nothing here. The sending side asks a once,
// naming the receiving device and what it would send, before anything is made or sent
// (step 5 of the direct move's order in the setup file's format): a no stops the other device, and the other device leaving meanwhile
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
		if errors.Is(perr, adapter.ErrOlderCode) {
			return Paired{}, ErrOlderCode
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
	signedIn *bool
	err      error
}

func (p Pairing) send(ctx context.Context, ch *adapter.Channel, a Asker) (Paired, error) {
	// The owner types the code shown here on the other device, which sends it in its hello: a
	// device that connected with the pairing code alone (photographed, overseen) does not have it.
	shown, err := confirmationCode()
	if err != nil {
		stopOther(ch)
		return Paired{}, err
	}
	p.tell(Step{Name: StepConfirm, Code: shown})
	parts := pairers(p.Exchange.Parts)
	offers := map[string]json.RawMessage{}
	for _, pr := range parts {
		data, err := pr.Offer(ctx, ch.Binding())
		if err != nil {
			stopOther(ch)
			return Paired{}, err
		}
		if data != nil {
			offers[pr.(Part).Name()] = data
		}
	}
	if err := ch.OfferCode(ctx, shown, offers); err != nil {
		stopOther(ch)
		return Paired{}, err
	}
	hello, err := unlessCancelled(ctx, func(ctx context.Context) (adapter.Hello, error) {
		return ch.ReceiveHello(ctx, p.Options.withDefaults().TypeCode)
	})
	if err != nil {
		// The other device hears why, as far as it still listens (its owner's wait ran out, say).
		if !errors.Is(err, adapter.ErrStopped) {
			stopOther(ch)
		}
		return Paired{}, err
	}
	// The code is proved, never sent (adapter.Channel.ConfirmCode): a device that relays another's
	// hello, or guessed, holds another key.
	if err := ch.ConfirmCode(ctx, hello); err != nil {
		stopOther(ch)
		if errors.Is(err, adapter.ErrWrongCode) {
			return Paired{}, ErrWrongCode
		}
		return Paired{}, err
	}
	device := hello.Device
	out := Paired{Sent: true, Device: device}
	for _, pr := range parts {
		if admitter, ok := pr.(Admitter); ok {
			if err := admitter.Admit(ctx, hello.Parts[pr.(Part).Name()]); err != nil {
				stopOther(ch)
				return out, err
			}
		}
	}
	// From here the receiver's next record is waited for, so its stop or a dropped link ends the
	// question at once; the wait is timed only from when the bundle goes.
	asking, stopAsking := context.WithCancel(ctx)
	defer stopAsking()
	done := make(chan doneResult, 1)
	go func() {
		// Not the job's ctx: a cancel must leave the stream open for the stop sent below (the
		// deferred Close still ends this wait).
		// After the bundle, the receiver may ask once for a sign-in to be approved here: the page is
		// opened for the owner, and done is waited for.
		for {
			approve, d, err := ch.ReceiveAfterBundle(context.WithoutCancel(ctx))
			if approve != nil {
				p.tell(Step{Name: StepApprove, URI: approve.URI, UserCode: approve.UserCode, Account: approve.Account})
				continue
			}
			if err != nil {
				done <- doneResult{err: err}
			} else {
				done <- doneResult{restored: d.Restored, signedIn: d.SignedIn}
			}
			break
		}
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
	delivered := false
	defer func() {
		// A move that ended before its done told each part so: what it kept for it goes.
		if !delivered {
			for _, pr := range parts {
				pr.Delivered(context.WithoutCancel(ctx), false, nil)
			}
		}
	}()
	for _, pr := range parts {
		if err := pr.Received(ctx, hello.Parts[pr.(Part).Name()]); err != nil {
			stopOther(ch)
			return out, err
		}
	}
	b, _, err := p.Exchange.ExportBundle(context.WithValue(ctx, forMoveKey{}, true))
	if err != nil {
		stopOther(ch)
		return out, err
	}
	if err := ch.SendBundle(ctx, b); err != nil {
		if ctx.Err() != nil {
			stopOther(ch)
		}
		return out, err
	}
	p.tell(Step{Name: StepSent})
	select {
	case d := <-done:
		out.Restored = d.restored
		if d.err == nil {
			delivered = true
			for _, pr := range parts {
				pr.Delivered(context.WithoutCancel(ctx), d.restored, d.signedIn)
			}
		}
		return out, d.err
	case <-ctx.Done():
		stopOther(ch)
		return out, ctx.Err()
	}
}

func (p Pairing) receive(ctx context.Context, ch *adapter.Channel, a Asker) (Paired, error) {
	offered, err := unlessCancelled(ctx, ch.ReceiveCodeOffer)
	if err != nil {
		if ctx.Err() != nil {
			stopOther(ch)
		}
		return Paired{}, err
	}
	// While the owner types the code, the other device's tag (once the hello went) or its leaving is
	// waited for: a stop, or its wait running out, ends the question at once.
	asking, stopAsking := context.WithCancel(ctx)
	defer stopAsking()
	confirmed := make(chan error, 1)
	go func() {
		// Not the job's ctx: a cancel must leave the stream open for the stop sent below (the
		// deferred Close still ends this wait).
		err := ch.ReceiveConfirm(context.WithoutCancel(ctx))
		confirmed <- err
		if err != nil {
			stopAsking()
		}
	}()
	typed, err := a.Ask(asking, codeQuestion())
	if err != nil {
		select {
		case why := <-confirmed:
			if why != nil {
				return Paired{}, why
			}
		default:
		}
		stopOther(ch)
		return Paired{}, err
	}
	hello := adapter.Hello{Device: p.Exchange.Device, Code: strings.TrimSpace(typed.Code)}
	for _, pr := range pairers(p.Exchange.Parts) {
		name := pr.(Part).Name()
		data, err := pr.Hello(ctx, offered[name], ch.Binding())
		if err != nil {
			stopOther(ch)
			return Paired{}, err
		}
		if data != nil {
			if hello.Parts == nil {
				hello.Parts = map[string]json.RawMessage{}
			}
			hello.Parts[name] = data
		}
	}
	if err := ch.SendHello(ctx, hello); err != nil {
		if ctx.Err() != nil {
			stopOther(ch)
		}
		return Paired{}, err
	}
	// The other device answers the hello at once, before its owner is asked: from now the wait for
	// its tag is timed, and the owner's cancel ends it.
	ch.TimeTheWait()
	select {
	case err := <-confirmed:
		if errors.Is(err, adapter.ErrWrongCode) {
			return Paired{}, ErrWrongCode
		}
		if err != nil {
			return Paired{}, err
		}
	case <-ctx.Done():
		stopOther(ch)
		return Paired{}, ctx.Err()
	}
	b, err := unlessCancelled(ctx, ch.ReceiveBundle)
	if err != nil {
		if errors.Is(err, adapter.ErrUnsupported) || ctx.Err() != nil {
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
	var signedIn *bool
	out.SignIn, signedIn = p.signInHere(running, ch, b)
	// What was brought here stays, whether or not the other device still hears it was.
	_ = ch.SendDone(context.WithoutCancel(ctx), adapter.Done{Restored: true, SignedIn: signedIn})
	for _, pr := range pairers(p.Exchange.Parts) {
		pr.Brought(context.WithoutCancel(ctx))
	}
	return out, nil
}

// signInHere signs this device in to the accounts the parts of b name for a sign-in and the setup
// brought without one, by a sign-in approved on the other device: at most one is asked of it, as
// the channel takes one approve. It says how the accounts got their sign-in (Paired.SignIn), and
// for done whether the one approve asked went through (nil when none was asked).
func (p Pairing) signInHere(ctx context.Context, ch *adapter.Channel, b adapter.Bundle) (string, *bool) {
	var addresses []string
	for _, pr := range pairers(p.Exchange.Parts) {
		if part, ok := b.Parts[pr.(Part).Name()]; ok {
			addresses = append(addresses, pr.SignInHere(part.Content)...)
		}
	}
	if len(addresses) == 0 || p.Exchange.SignIn == nil {
		return SignInNone, nil
	}
	how := SignInCopied
	var signedIn *bool
	asked := false
	for _, address := range addresses {
		err := p.Exchange.SignIn(ctx, address, func(a Approval) error {
			if asked {
				return ErrNoDeviceSignIn
			}
			asked = true
			p.tell(Step{Name: StepApproving})
			return ch.SendApprove(ctx, adapter.Approve{URI: a.URI, UserCode: a.UserCode, ExpiresIn: a.ExpiresIn, Account: address})
		})
		switch {
		case errors.Is(err, ErrSignInNotNeeded):
		case err == nil:
			yes := true
			signedIn = &yes
			if how != SignInDeviceGrantFallback {
				how = SignInDeviceGrant
			}
		default:
			// The owner signs in here instead, as for any account brought without its sign-in.
			how = SignInDeviceGrantFallback
		}
	}
	if asked && signedIn == nil {
		no := false
		signedIn = &no
	}
	return how, signedIn
}

// codeDigits is how many digits the confirmation code has.
const codeDigits = 6

// confirmationCode is a new confirmation code: codeDigits decimal digits from a secure generator.
func confirmationCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%0*d", codeDigits, n.Int64()), nil
}

// codeQuestion asks the receiving side's owner for the code the other device shows.
func codeQuestion() Question {
	return Question{Kind: QuestionCode, Source: SourceDevice,
		Title: Wording{"Enter the code shown on your other device", "Ange koden som visas på din andra enhet"}}
}

// unlessCancelled is what receive gives, or ctx's error once the owner cancelled. The wait itself
// is not under ctx, which would close the stream: it is left open for the stop that tells the other
// device, and the caller's Close ends the wait.
func unlessCancelled[T any](ctx context.Context, receive func(context.Context) (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	got := make(chan result, 1)
	go func() {
		value, err := receive(context.WithoutCancel(ctx))
		got <- result{value, err}
	}()
	select {
	case r := <-got:
		return r.value, r.err
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	}
}

// stopOther tells the other device the move stopped, as far as it still listens.
func stopOther(ch *adapter.Channel) {
	ctx, cancel := context.WithTimeout(context.Background(), stopTime)
	defer cancel()
	_ = ch.SendStop(ctx)
}
