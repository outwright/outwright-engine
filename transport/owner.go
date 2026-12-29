// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"slices"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
)

// reasonOwner is where a job waiting on a setup question says the owner is wanted.
const reasonOwner = "Waiting for your answer in Outwright or the terminal"

// reach is one way to the owner: a client and the session it is reached on.
type reach struct {
	c       *conn
	session acp.SessionId
}

// ownerReaches is whether c is a way to the owner for the job's setup questions: a verified
// Outwright app, or the client that submitted the job when it said it can put questions to the
// owner. The questions go to these, and only these may answer one, also on attaching.
func (j *job) ownerReaches(c *conn) bool {
	return c.ownersApp() || c == j.owner && j.expectOwner
}

// owners is every way to the owner for a job (ownerReaches), each once: the submitting client on
// its session, a verified app outside any job.
func (k *jobSink) owners() []reach {
	var out []reach
	j := k.j
	if j.owner != nil && j.ownerReaches(j.owner) {
		out = append(out, reach{j.owner, j.ownerSession})
	}
	for _, c := range k.s.verifiedConns() {
		if c != j.owner {
			out = append(out, reach{c, c.broadcastSession})
		}
	}
	return out
}

// AskOwner puts a question to the owner (see commands.Owner): to every way to the owner at once,
// the first answer winning. With none, or when all refuse, the job waits for one of Outwright's
// own apps to attach and answer, until it is cancelled or the question times out.
func (k *jobSink) AskOwner(ctx context.Context, q protocol.Ask) (protocol.Answer, error) {
	if q.Kind == "" || q.Kind == protocol.KindConfirm {
		q.Kind = protocol.KindSetup
	}
	targets := k.owners()
	if q.Kind == protocol.KindPresence {
		// The signing key is the app's: a client that only says it can put questions to the owner
		// could answer with anything.
		targets = slices.DeleteFunc(targets, func(r reach) bool { return !r.c.ownersApp() })
	}
	return k.s.waitForAnswer(ctx, k.j, q, reasonOwner, func(ctx context.Context) (protocol.Answer, error) {
		return askFirst(ctx, targets, q)
	})
}

// TellOwner shows a note to the owner alone, as a progress event of the job on each way to the
// owner, never in the job's replay or to another watcher.
func (k *jobSink) TellOwner(ctx context.Context, note string, payload any) error {
	targets := k.owners()
	if len(targets) == 0 {
		return commands.Fail(protocol.CodeOwnerNeeded, "no Outwright app or terminal can show it to the owner")
	}
	e := protocol.Event{Type: protocol.TypeProgress, JobID: k.j.id, Note: note}
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		e.Payload = b
	}
	for _, r := range targets {
		r.c.emit(ctx, r.session, e)
	}
	return nil
}

// askFirst puts a question on every way at once; the first answer wins and the others are
// withdrawn. When every one refuses, or there is none, it is errAskRefused.
func askFirst(ctx context.Context, targets []reach, q protocol.Ask) (protocol.Answer, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	answers := make(chan protocol.Answer, len(targets))
	refused := make(chan struct{}, len(targets))
	for _, r := range targets {
		go func() {
			if a, err := r.c.ask(ctx, r.session, q); err == nil {
				answers <- a
				return
			}
			refused <- struct{}{}
		}()
	}
	for range targets {
		select {
		case a := <-answers:
			return a, nil
		case <-refused:
		case <-ctx.Done():
			return protocol.Answer{}, ctx.Err()
		}
	}
	return protocol.Answer{}, errAskRefused
}

// AskOwner passes a question for the owner on, with the secrets out of it.
func (k scrubSink) AskOwner(ctx context.Context, q protocol.Ask) (protocol.Answer, error) {
	o, ok := k.inner.(commands.Owner)
	if !ok {
		return protocol.Answer{}, commands.Fail(protocol.CodeOwnerNeeded, "the owner can't be asked here")
	}
	return o.AskOwner(ctx, k.secrets.Ask(q))
}

// TellOwner passes a note for the owner on, with the secrets out of it.
func (k scrubSink) TellOwner(ctx context.Context, note string, payload any) error {
	o, ok := k.inner.(commands.Owner)
	if !ok {
		return commands.Fail(protocol.CodeOwnerNeeded, "the owner can't be told here")
	}
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		payload = json.RawMessage(k.secrets.JSON(b))
	}
	return o.TellOwner(ctx, k.secrets.Text(note), payload)
}
