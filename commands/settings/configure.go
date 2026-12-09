// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package settings

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
)

// What configure.change changes.
const (
	ConfigureSetting         = "setting"
	ConfigureDefaultCalendar = "default_calendar"
	ConfigureSubscription    = "subscription"
)

// Resolver finds a catalogued command and checks its params, as the command registry's Resolve.
type Resolver func(name string, params map[string]string) (commands.Spec, map[string]string, error)

// configured is a change configure.change will make, checked before the owner is asked.
type configured struct {
	key   string
	value json.RawMessage
	// spec and params are the command that makes a change other than a setting.
	spec   commands.Spec
	params map[string]string
}

// Configure is configure.change (accounts): the changes an agent makes to the owner's settings
// that no command of class accounts makes (a setting, the default calendar, a subscribed calendar's
// name and colour), so each is asked of the owner whatever it is and whatever the owner lets agents
// do. What agents may do is never among them. set is nil where no settings are kept (a catalog
// alone); resolve finds the commands it makes a change through.
func Configure(set *Registry, resolve Resolver) commands.Spec {
	prepare := func(ctx context.Context, req commands.Request) (any, error) {
		p := req.Params
		switch p["kind"] {
		case ConfigureSetting:
			key := strings.TrimSpace(p["key"])
			if key == "" {
				return nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "say which setting, by its key as the settings show it", Param: "key"}
			}
			if lower := strings.ToLower(key); strings.HasPrefix(lower, "gate.") || strings.HasPrefix(lower, "agents.") {
				return nil, &commands.Failure{Code: protocol.CodeRefused, Msg: "what agents may do is the owner's to set, in Outwright", Param: "key"}
			}
			if set == nil {
				return nil, commands.Fail(protocol.CodeResolveFailed, "no settings are kept here")
			}
			setting, _, err := set.find(ctx, key)
			if err != nil {
				return nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: err.Error(), Param: "key"}
			}
			value := json.RawMessage(p["value"])
			var quoted string
			switch {
			case setting.Control == Text && json.Unmarshal(value, &quoted) == nil:
				// A text given as a JSON string is that text, not the text with its quotes.
			case setting.Control == Text || !json.Valid(value):
				// A text setting takes what is given as text, even text that reads as JSON (123);
				// plain text is a text for any setting.
				value, _ = json.Marshal(p["value"])
			}
			// Checked before the owner is asked, so a yes is never to a change that then fails.
			if err := set.check(ctx, setting, value); err != nil {
				return nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: err.Error(), Param: "value"}
			}
			return configured{key: key, value: value}, nil
		case ConfigureDefaultCalendar:
			spec, params, err := resolve("calendar.default", map[string]string{"calendar": p["calendar"]})
			if err != nil || p["calendar"] == "" {
				return nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "say which calendar", Param: "calendar"}
			}
			return configured{spec: spec, params: params}, nil
		case ConfigureSubscription:
			spec, params, err := resolve("subscriptions.update", map[string]string{"calendar": p["calendar"], "name": p["name"], "color": p["color"]})
			if err != nil || p["calendar"] == "" || p["name"] == "" || p["color"] == "" {
				return nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "say which subscribed calendar, its name and its colour", Param: "calendar"}
			}
			return configured{spec: spec, params: params}, nil
		}
		return nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "say what to change: a setting, the default calendar or a subscription", Param: "kind"}
	}
	return commands.Spec{
		Command: protocol.Command{
			Name: "configure.change", Title: "Change a setting", Group: "Daemon",
			Summary: "Change a setting, the default calendar, or a subscribed calendar's name and colour, always asking the owner first. " +
				"What agents may do is not among them.",
			Class: protocol.ClassAccounts,
			Params: []protocol.Param{
				{Name: "kind", Kind: protocol.KindString, Required: true,
					Choices: []string{ConfigureSetting, ConfigureDefaultCalendar, ConfigureSubscription}},
				{Name: "key", Kind: protocol.KindString, Help: "The setting, by its key as the settings show it, such as default_account"},
				{Name: "value", Kind: protocol.KindString, Help: "Its new value: for a text setting the text itself, for any other JSON such as true or 30"},
				{Name: "calendar", Kind: protocol.KindID, Of: protocol.OfCalendar, Help: "The calendar"},
				{Name: "name", Kind: protocol.KindString, Help: "A subscribed calendar's new name"},
				{Name: "color", Kind: protocol.KindString, Help: "A subscribed calendar's new colour, such as #3366cc"},
			},
			Trusted: []string{"key"},
		},
		Prepare: prepare,
		Confirm: func(req commands.Request) protocol.Ask {
			c, _ := req.Prepared.(configured)
			switch {
			case c.key != "":
				return protocol.Ask{Text: fmt.Sprintf("Let an agent change the setting %s to %s?", strconv.Quote(c.key), c.value)}
			case c.spec.Name == "calendar.default":
				return protocol.Ask{Text: "Let an agent choose your default calendar?"}
			case c.spec.Name != "":
				return protocol.Ask{Text: fmt.Sprintf("Let an agent rename a subscribed calendar to %s?", strconv.Quote(c.params["name"]))}
			}
			return protocol.Ask{Text: "Let an agent change a setting?"}
		},
		Run: func(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
			c, ok := req.Prepared.(configured)
			if !ok {
				prepared, err := prepare(ctx, req)
				if err != nil {
					return commands.Result{}, err
				}
				c, _ = prepared.(configured)
			}
			if c.spec.Run != nil {
				inner := commands.Request{Params: c.params, Writer: req.Writer, Owner: req.Owner}
				if c.spec.Prepare != nil {
					prepared, err := c.spec.Prepare(ctx, inner)
					if err != nil {
						return commands.Result{}, err
					}
					inner.Prepared = prepared
				}
				return c.spec.Run(ctx, inner, sink)
			}
			// The gate asked the owner about this change, so it is not asked again; what the setting
			// asks beyond it (changes it would lose) goes to the owner as the gate's question goes,
			// never to the agent. The owner's own call is asked nothing.
			var confirm Confirm
			if confirmer, ok := sink.(commands.Confirmer); ok {
				confirm = confirmer.Confirm
			}
			if req.Owner {
				confirm = func(context.Context, protocol.Ask) error { return nil }
			}
			v, err := set.set(ctx, c.key, c.value, confirm, true)
			if err != nil {
				return commands.Result{}, err
			}
			return commands.Result{Payload: map[string]any{"key": c.key, "value": v}, Answer: "Changed."}, nil
		},
	}
}
