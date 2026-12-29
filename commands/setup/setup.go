// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/commands/transfer"
	"github.com/outwright/outwright-engine/protocol"
	setupservice "github.com/outwright/outwright-engine/services/setup"
)

// Deps is what the setup commands work with.
type Deps struct {
	// Exchange makes this device's setup and brings one here; nil has no setup.
	Exchange *setupservice.Exchange
	// Pairing is the direct move's way to the other device; its Exchange is Exchange.
	Pairing setupservice.Pairing
	// Changed is told when a setup brought here changed anything, for the syncs to take up the
	// accounts and calendars added; nil tells nobody.
	Changed func(ctx context.Context) error
	// Transfers holds the setup files between their pieces, read and sent through the transfer
	// commands; nil gets one of the commands' own.
	Transfers *transfer.Transfers
	// MaxFile is the largest setup file taken; zero is the format's (protocol.SetupMaxFile).
	MaxFile int
	// PairingOnly is setups moving by pairing alone: no setup.export and no setup.import.
	PairingOnly bool
	// OwnerSign makes, on the owner of a pairing's sink, what a part signs with, put in the
	// pairing's context (setupservice.WithSignFunc); nil gives none.
	OwnerSign func(commands.Owner) setupservice.SignFunc
}

// ExportAnswer is setup.export's answer: the download its file is read through (transfer.download)
// and the file's size. Only the client that asked sees the download.
type ExportAnswer struct {
	Download string              `json:"download"`
	Size     int                 `json:"size"`
	Items    []setupservice.Item `json:"items"`
}

// PairAnswer is setup.pair's answer: which way the setup went, the other device's name, and on
// the receiving side what was brought here.
type PairAnswer struct {
	Sent     bool                 `json:"sent"`
	Device   string               `json:"device,omitempty"`
	Restored bool                 `json:"restored,omitempty"`
	Report   *setupservice.Report `json:"report,omitempty"`
	// SignIn is, on the receiving side, how the accounts a part named got their sign-in
	// (setupservice.Paired.SignIn).
	SignIn string `json:"signIn,omitempty"`
}

const group = "Setup"

// reportTrusted is the fields of a report and of a failure that are ours; the labels are the
// setup's.
var reportTrusted = []string{"kind", "reason", "failure"}

// SecretsReport is the confirm's report for a command whose asker can take every password and
// key: the program that asked gets the file, or can hold the code of the device it goes to.
var SecretsReport = json.RawMessage(`{"requester_gets_secrets":true}`)

// Commands is setup.items and setup.words (read), and setup.export, setup.import, setup.pair and
// setup.send, of the accounts class; where setups move by pairing alone (PairingOnly), without the
// setup file's two.
// setup.export and setup.send hand the program asking every password and key: they are not for
// agents, and their confirm says so.
func Commands(d Deps) []commands.Spec {
	if d.Transfers == nil {
		d.Transfers = transfer.New()
	}
	if d.MaxFile <= 0 {
		d.MaxFile = protocol.SetupMaxFile
	}
	specs := []commands.Spec{
		{
			Command: protocol.Command{
				Name: "setup.items", CLIPath: "setup preview", Title: "What a setup carries", Group: group,
				Summary: "List what a setup made now would carry: your accounts, calendars and keys.",
				Class:   protocol.ClassRead, Read: true,
				Trusted: []string{"kind"},
			},
			Run: d.items,
		},
		{
			Command: protocol.Command{
				Name: "setup.words", Title: "Words for a passphrase being typed", Group: group,
				Summary: "The words of the passphrase list that begin with what was typed, at most four: suggestions while a passphrase is typed.",
				Class:   protocol.ClassRead, Read: true, NotForAgents: true,
				Params: []protocol.Param{{Name: "prefix", Kind: protocol.KindString, Required: true, Secret: true}},
			},
			Run: func(_ context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
				words := setupservice.SuggestedWords(req.Params["prefix"], suggestedWords)
				return commands.Result{Payload: WordsAnswer{Words: words}, Private: words,
					Answer: fmt.Sprintf("%d words of the list.", len(words))}, nil
			},
		},
		{
			Command: protocol.Command{
				Name: "setup.strength", Title: "How strong a passphrase being typed is", Group: group,
				Summary: "How far a passphrase being typed has got toward what a setup file needs, and whether it is there.",
				Class:   protocol.ClassRead, Read: true, NotForAgents: true,
				Params:  []protocol.Param{{Name: "passphrase", Kind: protocol.KindString, Required: true, Secret: true}},
				Trusted: []string{"share", "enough"},
			},
			Run: func(_ context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
				share, enough := setupservice.PassphraseStrength(req.Params["passphrase"])
				answer := "Not strong enough yet."
				if enough {
					answer = "Strong enough."
				}
				return commands.Result{Payload: StrengthAnswer{Share: share, Enough: enough}, Answer: answer}, nil
			},
		},
		{
			Command: protocol.Command{
				Name: "setup.export", CLIPath: "setup export", CLICommon: true, Title: "Make a setup file", Group: group,
				Summary: "Make a setup file of this computer's accounts and keys, to bring them to another device. " +
					"It is locked with a passphrase you choose: a sentence only you would think of.",
				Class: protocol.ClassAccounts, NotForAgents: true, CLI: true,
				Params: []protocol.Param{{Name: "passphrase", Kind: protocol.KindString, Required: true, Secret: true, Twice: true,
					Help: "Passphrase (a sentence only you would think of)"}},
				Trusted: []string{"download", "size", "kind", "failure"},
			},
			Run: d.export,
			Confirm: func(commands.Request) protocol.Ask {
				return protocol.Ask{Text: "Make a setup file of your accounts and keys? Whoever gets the file and its passphrase gets every password and key in it.",
					Report: SecretsReport}
			},
		},
		{
			Command: protocol.Command{
				Name: "setup.import", CLIPath: "setup import", CLICommon: true, Title: "Bring a setup here from a file", Group: group,
				Summary: "Bring the accounts and keys of a setup file here. You are asked about each one that differs from what is here.",
				Class:   protocol.ClassAccounts,
				Params: []protocol.Param{
					{Name: "data", Kind: protocol.KindData, CLIName: "file", Positional: 1,
						Help: "The setup file, such as ~/Outwright.setup"},
					{Name: "upload", Kind: protocol.KindUpload, Secret: true, CLIHidden: true},
					{Name: "passphrase", Kind: protocol.KindString, Required: true, Secret: true,
						Help: "Passphrase of the setup file"},
					{Name: "handover", Kind: protocol.KindBool, CLIHidden: true},
				},
				Trusted: reportTrusted,
			},
			// The file is taken as the job starts, so an upload goes from the daemon's hold however the
			// job ends.
			Prepare: func(_ context.Context, req commands.Request) (any, error) {
				return importedFile(d.Transfers, d.MaxFile, req.Params)
			},
			Run:     d.importFile,
			Confirm: func(commands.Request) protocol.Ask { return protocol.Ask{Text: "Bring a setup here from a file?"} },
		},
		{
			Command: protocol.Command{
				Name: "setup.pair", CLIPath: "setup receive", Title: "Bring a setup here from another device", Group: group,
				Summary: "Bring the accounts and keys of another device on the same network here. " +
					"Type the code the other device shows, or press Enter to show a code here for the other device.",
				Class: protocol.ClassAccounts,
				Params: []protocol.Param{{Name: "code", Kind: protocol.KindString, Secret: true,
					Help: "Code from the other device (Enter to show one here)"}},
				Trusted: append([]string{"sent", "restored", "step"}, reportTrusted...),
			},
			Run: func(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
				return d.pair(ctx, req, sink, false)
			},
			Confirm: func(req commands.Request) protocol.Ask {
				if req.Params["code"] != "" {
					return protocol.Ask{Text: "Bring a setup here from the device that shows this code?"}
				}
				return protocol.Ask{Text: "Show a code to bring a setup here from another device?"}
			},
		},
		{
			Command: protocol.Command{
				Name: "setup.send", CLIPath: "setup send", Title: "Send this computer's setup to another device", Group: group,
				Summary: "Send this computer's accounts and keys to another device on the same network. " +
					"Type the code the other device shows, or press Enter to show a code here for the other device.",
				Class: protocol.ClassAccounts, NotForAgents: true, CLI: true,
				Params: []protocol.Param{{Name: "code", Kind: protocol.KindString, Secret: true,
					Help: "Code from the other device (Enter to show one here)"}},
				Trusted: []string{"sent", "restored", "step", "failure"},
			},
			Run: func(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
				return d.pair(ctx, req, sink, true)
			},
			Confirm: func(req commands.Request) protocol.Ask {
				text := "Show a code to send your accounts and keys to another device?"
				if req.Params["code"] != "" {
					text = "Send your accounts and keys to the device that shows this code?"
				}
				return protocol.Ask{Text: text + " The device it goes to gets every password and key.", Report: SecretsReport}
			},
		},
	}
	if d.PairingOnly {
		specs = slices.DeleteFunc(specs, func(s commands.Spec) bool { return s.Name == "setup.export" || s.Name == "setup.import" })
		// Pairing is then the everyday way, as the file is elsewhere.
		for i := range specs {
			specs[i].CLICommon = specs[i].CLICommon || specs[i].Name == "setup.pair"
		}
	}
	return specs
}

func (d Deps) exchange() (*setupservice.Exchange, error) {
	if d.Exchange == nil {
		return nil, errors.New("this version of Outwright can't make or bring in a setup")
	}
	return d.Exchange, nil
}

// suggestedWords is how many words setup.words suggests at most.
const suggestedWords = 4

// WordsAnswer is setup.words' answer: the list's words that begin with what was typed.
type WordsAnswer struct {
	Words []string `json:"words"`
}

// StrengthAnswer is setup.strength's answer: how far the passphrase has got toward a setup file's
// floor, in percent, and whether it is there.
type StrengthAnswer struct {
	Share  int  `json:"share"`
	Enough bool `json:"enough"`
}

// ItemsAnswer is setup.items' answer: what a setup made now would carry.
type ItemsAnswer struct {
	Items []setupservice.Item `json:"items"`
}

func (d Deps) items(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
	e, err := d.exchange()
	if err != nil {
		return commands.Result{}, err
	}
	items := e.Items(ctx)
	if items == nil {
		items = []setupservice.Item{}
	}
	return commands.Result{Payload: ItemsAnswer{Items: items}, Answer: "A setup made now would carry " + noun(len(items), "item") + "."}, nil
}

func (d Deps) export(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	e, err := d.exchange()
	if err != nil {
		return commands.Result{}, err
	}
	file, items, err := e.ExportTyped(ctx, req.Params["passphrase"])
	if err != nil {
		return commands.Result{}, setupErr("setup.export", err)
	}
	if items == nil {
		items = []setupservice.Item{}
	}
	token := d.Transfers.Offer(file)
	return commands.Result{
		Payload: ExportAnswer{Download: token, Size: len(file), Items: items},
		Answer:  "Made a setup file of " + noun(len(items), "item") + ".",
		Private: []string{token},
	}, nil
}

func (d Deps) importFile(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
	e, err := d.exchange()
	if err != nil {
		return commands.Result{}, err
	}
	file, prepared := req.Prepared.([]byte)
	if !prepared {
		if file, err = importedFile(d.Transfers, d.MaxFile, req.Params); err != nil {
			return commands.Result{}, err
		}
	}
	var report setupservice.Report
	if req.Owner && req.Params["handover"] == protocol.BoolYes {
		// The phone's handover: its own setup, brought to its new engine asking nothing.
		report, err = e.ImportHandover(ctx, file, req.Params["passphrase"])
	} else {
		var asker setupservice.Asker
		if asker, err = OwnerAsker(sink); err != nil {
			return commands.Result{}, err
		}
		report, err = e.ImportTyped(ctx, file, req.Params["passphrase"], asker)
	}
	if err != nil {
		return commands.Result{}, setupErr("setup.import", err)
	}
	if err := d.changed(ctx, report); err != nil {
		return commands.Result{}, err
	}
	return commands.Result{Payload: report, Answer: reportAnswer(report)}, nil
}

func (d Deps) pair(ctx context.Context, req commands.Request, sink commands.Sink, sends bool) (commands.Result, error) {
	e, err := d.exchange()
	if err != nil {
		return commands.Result{}, err
	}
	asker, err := ownerAsker(sink)
	if err != nil {
		return commands.Result{}, err
	}
	if d.OwnerSign != nil {
		ctx = setupservice.WithSignFunc(ctx, d.OwnerSign(asker.owner))
	}
	pairing := d.Pairing
	pairing.Exchange = e
	show := func(code string) error {
		// The code is the move's secret: shown to the owner alone, never in the job's replay.
		return asker.owner.TellOwner(ctx, "Scan or type this code on your other device: "+code,
			map[string]string{"pairing_code": code})
	}
	sink.Progress("Looking for the other device")
	pairing.Step = func(step setupservice.Step) {
		// What the owner's screen shows meanwhile; one that cannot be shown changes nothing.
		_ = asker.owner.TellOwner(ctx, stepNotes[step.Name], step)
	}
	paired, err := pairing.Pair(ctx, req.Params["code"], sends, show, asker)
	if err != nil {
		command := "setup.pair"
		if sends {
			command = "setup.send"
		}
		return commands.Result{}, d.pairingErr(command, err)
	}
	answer := PairAnswer{Sent: paired.Sent, Device: paired.Device, Restored: paired.Restored}
	if paired.Sent {
		text := "Sent this computer's accounts and keys."
		if !paired.Restored {
			text = "Sent this computer's accounts and keys, but the other device did not bring them in."
		}
		return commands.Result{Payload: answer, Answer: text}, nil
	}
	answer.Report = &paired.Report
	answer.SignIn = paired.SignIn
	if err := d.changed(ctx, paired.Report); err != nil {
		return commands.Result{}, err
	}
	return commands.Result{Payload: answer, Answer: reportAnswer(paired.Report)}, nil
}

// stepNotes is each step of a move in words, beside its payload.
var stepNotes = map[setupservice.StepName]string{
	setupservice.StepFinding:   "Looking for the other device",
	setupservice.StepConnected: "Connected to the other device",
	setupservice.StepSent:      "Sent; the other device brings it in",
	setupservice.StepConfirm:   "Type the code shown here on your other device",
	setupservice.StepApprove:   "Approve the other device's sign-in on the page that opened",
	setupservice.StepApproving: "Approve the sign-in on your other device",
}

func (d Deps) changed(ctx context.Context, r setupservice.Report) error {
	if d.Changed == nil || !r.ChangedAnything() {
		return nil
	}
	return d.Changed(ctx)
}

func reportAnswer(r setupservice.Report) string {
	if !r.ChangedAnything() {
		return "Nothing new was brought here."
	}
	return "Brought " + noun(len(r.Added)+len(r.Replaced)+len(r.Restored), "item") + " here."
}

// noun is "1 item", "3 items".
func noun(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// The failures a setup command's error names in its payload's failure, for a client to tell
// the owner what went wrong.
const (
	failureNotAPassphrase  = "notAPassphrase"
	failureWeakPassphrase  = "weakPassphrase"
	failureNotThisWay      = "notThisWay"
	failureNotACode        = "notACode"
	failureNewerCode       = "newerCode"
	failureOlderCode       = "olderCode"
	failureWrongCode       = "wrongCode"
	failureWrongPassphrase = "wrongPassphrase"
	failureTooLarge        = "tooLarge"
	failureUnsupported     = "unsupported"
	failureMalformed       = "malformed"
	failureNoNeighbours    = "noNeighbours"
	failureHandshakeFailed = "handshakeFailed"
	failureSpent           = "spent"
	failureTimedOut        = "timedOut"
	failureStopped         = "stopped"
	failureConnectionLost  = "connectionLost"
	failureDeviceLimit     = "deviceLimit"
)

// codePlusRequired is protocol.md's code for what only Plus does.
const codePlusRequired = "plus_required"

// setupFailures is each failure a setup tells apart: its error, its code ("" for the command's
// own <name>_failed), the failure named, and its text, which is ours: never the passphrase or
// the code.
var setupFailures = []struct {
	err           error
	code, failure string
	text          string
}{
	{setupservice.ErrDeviceLimit, codePlusRequired, failureDeviceLimit, "one more device needs Plus"},
	{setupservice.ErrNotAPassphrase, protocol.CodeResolveFailed, failureNotAPassphrase, "the passphrase is empty or too long"},
	{setupservice.ErrWeakPassphrase, protocol.CodeResolveFailed, failureWeakPassphrase, "the passphrase is too easy to guess; write an unusual sentence of seven words or more"},
	{setupservice.ErrNotThisWay, protocol.CodeResolveFailed, failureNotThisWay, "the code is for the other way round"},
	{setupservice.ErrNewerCode, protocol.CodeResolveFailed, failureNewerCode, "the code is from a newer version of Outwright; update this one first"},
	{setupservice.ErrOlderCode, protocol.CodeResolveFailed, failureOlderCode, "the other device has an older version of Outwright; update it, then try again"},
	{setupservice.ErrWrongCode, "", failureWrongCode, "the code typed on the other device did not match; nothing was sent"},
	{setupservice.ErrNotACode, protocol.CodeResolveFailed, failureNotACode, "that is not a code from Outwright on another device"},
	{setupservice.ErrWrongPassphrase, "", failureWrongPassphrase, "the passphrase does not open the file"},
	{setupservice.ErrTooLarge, protocol.CodeTooLarge, failureTooLarge, "the setup is larger than a setup can be"},
	{setupservice.ErrUnsupported, "", failureUnsupported, "the setup is from a newer version of Outwright; update this one first"},
	{setupservice.ErrMalformed, "", failureMalformed, "the setup is damaged"},
	{setupservice.ErrNoNeighbours, "", failureNoNeighbours, "this computer can't look for the other device; make a setup file instead"},
	{setupservice.ErrHandshakeFailed, "", failureHandshakeFailed, "the other device did not take the code, and the code is used up; start again for a new one"},
	{setupservice.ErrSpent, "", failureSpent, "a device connected but did not finish, and the code is used up; start again for a new one"},
	{setupservice.ErrTimedOut, "", failureTimedOut, "the other device was not found in time"},
	{setupservice.ErrStopped, "", failureStopped, "the other device stopped the move; nothing was brought here"},
	{setupservice.ErrConnectionLost, "", failureConnectionLost, "the connection to the other device was lost"},
}

// Failed is err as the setup commands name it, for another command that asks what a setup does
// (a passphrase too easy to guess): its code, and why in its payload's failure.
func Failed(command string, err error) error { return setupErr(command, err) }

// pairingErr is setupErr for a pairing: where setups move by pairing alone there is no setup file
// to make instead.
func (d Deps) pairingErr(command string, err error) error {
	out := setupErr(command, err)
	var failure *commands.Failure
	if d.PairingOnly && errors.Is(err, setupservice.ErrNoNeighbours) && errors.As(out, &failure) {
		failure.Msg = "this computer can't look for the other device; check that Outwright may use the local network"
	}
	return out
}

// setupErr is a failed setup of the command named as its code, with why in its payload.
func setupErr(command string, err error) error {
	for _, f := range setupFailures {
		if !errors.Is(err, f.err) {
			continue
		}
		code := f.code
		if code == "" {
			code = protocol.FailedCode(command)
		}
		payload, _ := json.Marshal(map[string]string{"failure": f.failure})
		failure := &commands.Failure{Code: code, Msg: f.text, Payload: payload}
		if f.failure == failureNotThisWay {
			// The code was shown by a device that brings a setup in where this one does too, or
			// sends where this one sends: the other command is the one to run.
			failure.Use = "setup.send"
			if command == "setup.send" {
				failure.Use = "setup.pair"
			}
		}
		return failure
	}
	return err
}

// asker puts the setup's questions to the owner as protocol questions of kind setup: the
// question's structure as the report, its English words as the text.
type asker struct{ owner commands.Owner }

// OwnerAsker asks the owner through sink, as a setup brought here does: owner_needed when sink
// cannot ask the owner.
func OwnerAsker(sink commands.Sink) (setupservice.Asker, error) { return ownerAsker(sink) }

func ownerAsker(sink commands.Sink) (asker, error) {
	o, ok := sink.(commands.Owner)
	if !ok {
		return asker{}, commands.Fail(protocol.CodeOwnerNeeded, "you can't be asked here, so nothing was done")
	}
	return asker{owner: o}, nil
}

func (a asker) Ask(ctx context.Context, q setupservice.Question) (setupservice.Answer, error) {
	report, err := json.Marshal(q)
	if err != nil {
		return setupservice.Answer{}, err
	}
	options := []string{protocol.AnswerUse, protocol.AnswerKeep, protocol.AnswerCancel}
	switch q.Kind {
	case setupservice.QuestionList, setupservice.QuestionSend:
		options = []string{protocol.AnswerUse, protocol.AnswerCancel}
	case setupservice.QuestionCode:
		// The answer's text is the code typed, or cancel.
		options = []string{protocol.AnswerCancel}
	}
	text := q.Text.English
	if text == "" {
		text = q.Title.English
	}
	answer, err := a.owner.AskOwner(ctx, protocol.Ask{Kind: protocol.KindSetup, Text: text, Options: options, Report: report})
	if err != nil {
		return setupservice.Answer{}, err
	}
	if q.Kind == setupservice.QuestionCode {
		if answer.Text == protocol.AnswerCancel {
			return setupservice.Answer{}, commands.Fail(protocol.CodeDeclined, "you stopped it; nothing was brought here")
		}
		return setupservice.Answer{Code: answer.Text}, nil
	}
	switch answer.Text {
	case protocol.AnswerUse:
		return setupservice.Answer{UseOther: true, LeaveOff: answer.LeaveOff}, nil
	case protocol.AnswerKeep:
		if q.Kind != setupservice.QuestionList && q.Kind != setupservice.QuestionSend {
			return setupservice.Answer{}, nil
		}
	}
	return setupservice.Answer{}, commands.Fail(protocol.CodeDeclined, "you stopped it; nothing was brought here")
}
