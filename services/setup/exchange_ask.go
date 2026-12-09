// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"slices"
	"strings"
	"time"

	adapter "github.com/outwright/outwright-engine/adapters/setup"
)

// QuestionKind is what a question asks: the list of what comes, or a difference.
type QuestionKind string

// The kinds of question: the list, then one per kind of difference.
const (
	// QuestionList is what comes, with a switch per account: answered with the accounts to leave
	// off this device.
	QuestionList          QuestionKind = "list"
	QuestionAccountSecret              = QuestionKind(DifferenceAccountSecret)
	QuestionSignature                  = QuestionKind(DifferenceSignature)
	QuestionServers                    = QuestionKind(DifferenceServers)
	// QuestionSend is the sending side's one question in a direct move: whether to send what it
	// would to the device named, answered with a yes (no error) or a no (an error).
	QuestionSend QuestionKind = "send"
)

// Source is where a setup comes from, which a question names.
type Source string

// The sources.
const (
	SourceFile   Source = "file"
	SourceDevice Source = "device"
)

// Wording is a text in English and in Swedish.
type Wording struct {
	English string `json:"en"`
	Swedish string `json:"sv"`
}

// Question is one thing the owner is asked while a setup is brought here, with its structured
// fields and its wording. It never carries a secret.
type Question struct {
	Kind   QuestionKind `json:"kind"`
	Source Source       `json:"source"`
	// Part and ID are the difference's; "" for the list.
	Part string `json:"part,omitempty"`
	ID   string `json:"id,omitempty"`
	// Account is the address the difference is about.
	Account string `json:"account,omitempty"`
	// Device is, for the send question, the receiving device's name as it gave it, and for the
	// list the name of the device the setup was made on; cleaned, possibly empty.
	Device string `json:"device,omitempty"`
	// Created is, for the list, when the setup was made (RFC 3339, UTC).
	Created string `json:"created,omitempty"`
	// Here and There summarise this device's side and the other's, when either may be shown.
	Here  string `json:"here,omitempty"`
	There string `json:"there,omitempty"`
	// Items is what comes, for the list; LeftOff is the accounts switched off now (remembered from
	// an earlier run), addresses in lower case.
	Items   []Item   `json:"items,omitempty"`
	LeftOff []string `json:"leftOff,omitempty"`
	// NotInThisBuild and Unreadable are, for the list, the titles of the parts left out: those
	// this build does not read, and those whose content could not be read ("" for a part with
	// nothing fit to show).
	NotInThisBuild []string `json:"notInThisBuild,omitempty"`
	Unreadable     []string `json:"unreadable,omitempty"`
	// Title, Text, Use and Keep are the question's words: its title, what it says, the answer that
	// takes the other side's (the default) or brings the list here, and the one that keeps this
	// device's ("" for the list).
	Title Wording `json:"title"`
	Text  Wording `json:"text"`
	Use   Wording `json:"use"`
	Keep  Wording `json:"keep"`
}

// Answer is the owner's answer: whether to take the other side's, or for the list, the accounts
// to leave off.
type Answer struct {
	UseOther bool     `json:"useOther,omitempty"`
	LeaveOff []string `json:"leaveOff,omitempty"`
}

// Asker asks the owner, and waits for the answer until ctx ends.
type Asker interface {
	Ask(ctx context.Context, q Question) (Answer, error)
}

// Run brings a setup file's bundle here: it lists what comes with a switch per account, asks each
// difference of the accounts left on one at a time, then adds everything at once. An error from
// a, or ctx ending, before that ends the run with nothing added and nothing remembered.
func (e *Exchange) Run(ctx context.Context, b adapter.Bundle, a Asker) (Report, error) {
	return e.run(ctx, b, SourceFile, a)
}

// RunMove is Run for a setup moved from the other device, asking in its words.
func (e *Exchange) RunMove(ctx context.Context, b adapter.Bundle, a Asker) (Report, error) {
	return e.run(ctx, b, SourceDevice, a)
}

func (e *Exchange) run(ctx context.Context, b adapter.Bundle, source Source, a Asker) (Report, error) {
	p := e.Preview(ctx, b)
	leaving := p.LeftOff
	accounts := p.accounts()
	// The list is asked whenever anything comes, accounts or not: nothing is added unseen.
	if slices.ContainsFunc(p.Items, func(part PartItems) bool { return len(part.Items) > 0 }) {
		answer, err := a.Ask(ctx, listQuestion(p, source))
		if err != nil {
			return Report{}, err
		}
		leaving = nil
		for _, address := range answer.LeaveOff {
			if address = strings.ToLower(address); accounts[address] {
				leaving = append(leaving, address)
			}
		}
	}
	off := setOf(leaving...)
	var replacing []Difference
	for _, d := range p.Differences {
		if off[strings.ToLower(d.Label)] {
			continue
		}
		answer, err := a.Ask(ctx, differenceQuestion(d, source))
		if err != nil {
			return Report{}, err
		}
		if answer.UseOther {
			replacing = append(replacing, d)
		}
	}
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	// Once begun, the adding runs to its end: each item is whole or not there, and stopping
	// between parts would leave some of the owner's answers carried out and others not.
	return e.Restore(context.WithoutCancel(ctx), p, replacing, leaving), nil
}

func listQuestion(p Preview, source Source) Question {
	q := Question{Kind: QuestionList, Source: source, LeftOff: p.LeftOff, Device: p.Bundle.ShownDevice(),
		NotInThisBuild: p.NotInThisBuild, Unreadable: p.Unreadable}
	if !p.Bundle.Created.IsZero() {
		q.Created = p.Bundle.Created.UTC().Format(time.RFC3339)
	}
	for _, part := range p.Items {
		q.Items = append(q.Items, part.Items...)
	}
	if source == SourceDevice {
		q.Title = Wording{"Bring here", "Hämta hit"}
		q.Text = Wording{
			"Your keys are set up as on your other device. Everything else you already have here stays as it is; " +
				"if something differs, you're asked about it. " +
				"Your other device waits up to 5 minutes. If it stops waiting, nothing is brought here.",
			"Dina nycklar ställs in som på din andra enhet. Allt annat du redan har här förblir som det är. " +
				"Skiljer sig något får du frågan om det. " +
				"Din andra enhet väntar i upp till 5 minuter. Slutar den vänta hämtas ingenting hit."}
	} else {
		q.Title = Wording{"Import", "Läs in"}
		q.Text = Wording{
			"Your keys are set up as in the file. Everything else you already have here stays as it is. " +
				"If something differs, you're asked about it after you tap Import.",
			"Dina nycklar ställs in som i filen. Allt annat du redan har här förblir som det är. " +
				"Skiljer sig något får du frågan när du har tryckt på Läs in."}
	}
	q.Use = q.Title
	return q
}

// sendQuestion is the sending side's question: the receiving device and what would go to it.
func sendQuestion(device string, items []Item) Question {
	q := Question{Kind: QuestionSend, Source: SourceDevice, Device: device, Items: items,
		Title: Wording{"Send", "Skicka"}, Use: Wording{"Send", "Skicka"}}
	if device == "" {
		q.Text = Wording{"Send your accounts and keys to your other device?",
			"Vill du skicka dina konton och nycklar till din andra enhet?"}
	} else {
		q.Text = Wording{"Send your accounts and keys to " + device + "?",
			"Vill du skicka dina konton och nycklar till " + device + "?"}
	}
	return q
}

// differenceQuestion is the spec's pop-up for d: what was noticed and for which account.
func differenceQuestion(d Difference, source Source) Question {
	q := Question{Kind: QuestionKind(d.Kind), Source: source, Part: d.Part, ID: d.ID, Account: d.Label,
		Here: d.Here, There: d.There,
		Title: Wording{"Different on this device", "Annorlunda på den här enheten"},
		Use:   Wording{"Use it", "Använd"},
		Keep:  Wording{"Keep this one", "Behåll den här enhetens"}}
	address := d.Label
	device := source == SourceDevice
	switch d.Kind {
	case DifferenceAccountSecret:
		if device {
			q.Text = Wording{"The password for " + address + " is different on your other device. Use it here?",
				"Lösenordet för " + address + " är ett annat på din andra enhet. Vill du använda det på den här enheten?"}
		} else {
			q.Text = Wording{"The password for " + address + " is different in the file. Use it here?",
				"Lösenordet för " + address + " är ett annat i filen. Vill du använda det på den här enheten?"}
		}
	case DifferenceSignature:
		if device {
			q.Text = Wording{"The signature for " + address + " is different on your other device. Use it here?",
				"Signaturen för " + address + " skiljer sig på din andra enhet. Vill du använda den på den här enheten?"}
		} else {
			q.Text = Wording{"The signature for " + address + " is different in the file. Use it here?",
				"Signaturen för " + address + " skiljer sig i filen. Vill du använda den på den här enheten?"}
		}
	case DifferenceServers:
		q.Use = Wording{"Use them", "Använd"}
		if device {
			q.Text = Wording{"The server details for " + address + " are different on your other device. Use them here?",
				"Serveruppgifterna för " + address + " skiljer sig på din andra enhet. Vill du använda dem på den här enheten?"}
		} else {
			q.Text = Wording{"The server details for " + address + " are different in the file. Use them here?",
				"Serveruppgifterna för " + address + " skiljer sig i filen. Vill du använda dem på den här enheten?"}
		}
	}
	return q
}
