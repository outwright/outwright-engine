// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
)

// hidden takes the place of a secret param's value wherever a command let it slip.
const hidden = protocol.Hidden

// secretValues are the values of the request's secret params.
func secretValues(spec commands.Spec, req commands.Request) protocol.Secrets {
	var out protocol.Secrets
	for _, p := range spec.Params {
		if v := req.Params[p.Name]; p.Secret && v != "" {
			out = append(out, v)
		}
	}
	return out
}

// scrubEvent is an event with the secrets out of its text and payload.
func scrubEvent(e protocol.Event, secrets protocol.Secrets) protocol.Event { return secrets.Event(e) }

// scrubAsk is a question with the secrets out of its text and report.
func scrubAsk(q protocol.Ask, secrets protocol.Secrets) protocol.Ask { return secrets.Ask(q) }

// scrubSink is a running command's sink with the secrets out of what it says and asks.
type scrubSink struct {
	inner   commands.Sink
	secrets protocol.Secrets
}

func (k scrubSink) Progress(note string) { k.inner.Progress(k.secrets.Text(note)) }

// Report passes what the command found so far on, when the sink under it can tell it, with the
// secrets out of its note and payload.
func (k scrubSink) Report(note string, payload any) {
	r, ok := k.inner.(commands.Reporter)
	if !ok {
		return
	}
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return
		}
		payload = json.RawMessage(k.secrets.JSON(b))
	}
	r.Report(k.secrets.Text(note), payload)
}

func (k scrubSink) Ask(ctx context.Context, q protocol.Ask) (protocol.Answer, error) {
	return k.inner.Ask(ctx, k.secrets.Ask(q))
}

// Confirm passes a question for the owner on, when the sink under it can put one.
func (k scrubSink) Confirm(ctx context.Context, q protocol.Ask) error {
	c, ok := k.inner.(commands.Confirmer)
	if !ok {
		return commands.Fail(protocol.CodeOwnerNeeded, "the owner can't be asked here")
	}
	return c.Confirm(ctx, k.secrets.Ask(q))
}
