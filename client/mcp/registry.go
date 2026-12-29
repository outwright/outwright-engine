// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/client/names"
	"github.com/outwright/outwright-engine/protocol"
)

// Tool is one tool an agent is offered: one job, of one gate class, made of the daemon commands
// it uses. A build's tools join the registry at program start (Register), before Serve.
type Tool struct {
	// Summary is the tool's description; Brief, a few words of it, is its line in the server's
	// instructions, which have room for little beside the search language.
	Name, Title, Summary, Brief string
	// Class is the gate class of everything the tool does: it calls only commands of this class
	// or a lighter one (read; change under delete).
	Class       protocol.Class
	Destructive bool
	// Params are what an agent gives; every tool also takes cursor.
	Params []protocol.Param
	// Uses are the daemon commands Call may run.
	Uses []string
	// Merge are commands whose params the tool also takes, each optional, as the daemon declares
	// them (but those named in Omit, and those the tool declares itself): a tool that runs one of
	// many commands by a choice (configure) takes what each of them does, and passes each only its
	// own (Call.ArgsFor).
	Merge []string
	Omit  []string
	// Needs drops a choice of a param when the daemon lacks the command it needs:
	// "part=openpgp" → "openpgp.keys".
	Needs map[string]string
	// Offered says whether the tool is offered on this daemon (nil: always). It is asked when an
	// agent connects and again on every call; Refusal is the answer to a call it says no to.
	Offered func(ctx context.Context, d Daemon) bool
	Refusal string
	// Terse is an acting tool whose answer leaves out what the agent gave it: it carries the ids
	// and the outcome, the fields its commands trust.
	Terse bool
	// Only are the fields an answer carries, at any depth, with or without Terse (none set: all
	// of them): what was written is read with a reading tool, so a writing answer names it by id.
	Only []string
	// Call does the tool's job.
	Call func(ctx context.Context, c *Call) *sdk.CallToolResult
}

var registry struct {
	mu    sync.Mutex
	tools []Tool
}

// Register adds tools to those Serve offers. A name already taken is an error, and that tool is
// not added.
func Register(tools ...Tool) error {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	var errs []error
	for _, t := range tools {
		if slices.ContainsFunc(registry.tools, func(o Tool) bool { return o.Name == t.Name }) {
			errs = append(errs, fmt.Errorf("mcp: the tool %s is registered already", t.Name))
			continue
		}
		registry.tools = append(registry.tools, t)
	}
	return errors.Join(errs...)
}

// registered are the tools registered, by name.
func registered() []Tool {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	out := slices.Clone(registry.tools)
	slices.SortFunc(out, func(a, b Tool) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// forCatalog is the tool as this daemon can serve it, and whether it can at all: a choice whose
// command the daemon lacks is dropped, a query param learns its language from the command that
// takes it, and a tool none of whose commands the daemon has is not offered.
func (t Tool) forCatalog(cat map[string]protocol.Command) (Tool, bool) {
	if !slices.ContainsFunc(t.Uses, func(n string) bool { return cat[n].Available }) {
		return t, false
	}
	for _, n := range t.Uses {
		if c := cat[n]; c.Available && !within(t.Class, c.Class) {
			return t, false
		}
	}
	params := make([]protocol.Param, 0, len(t.Params))
	for _, p := range t.Params {
		if len(p.Choices) > 0 {
			p.Choices = slices.DeleteFunc(slices.Clone(p.Choices), func(choice string) bool {
				need, ok := t.Needs[p.Name+"="+choice]
				return ok && !cat[need].Available
			})
			if p.Default != "" && !slices.Contains(p.Choices, p.Default) {
				p.Default = ""
			}
		}
		if p.Kind == protocol.KindQuery && p.Grammar == "" {
			p.Grammar = grammarOf(cat, t.Uses, p.Name)
		}
		params = append(params, p)
	}
	for _, n := range t.Merge {
		c := cat[n]
		if !c.Available {
			continue
		}
		for _, p := range agentParams(c.Params) {
			if p.CLIHidden || slices.Contains(t.Omit, p.Name) || slices.ContainsFunc(t.Params, func(o protocol.Param) bool { return o.Name == p.Name }) {
				continue
			}
			if i := slices.IndexFunc(params, func(o protocol.Param) bool { return o.Name == p.Name }); i >= 0 {
				// Taken by several commands: a secret if any takes it as one, and described only
				// where they all say the same.
				params[i].Secret = params[i].Secret || p.Secret
				if params[i].Help != p.Help {
					params[i].Help = ""
				}
				if params[i].Default != p.Default {
					params[i].Default = ""
				}
				switch {
				case params[i].Kind != p.Kind:
					// Taken as different kinds: as text, which each command checks itself.
					params[i].Kind, params[i].Choices, params[i].Fields = protocol.KindString, nil, nil
				case len(params[i].Choices) > 0 && len(p.Choices) > 0:
					params[i].Choices = slices.Clone(params[i].Choices)
					for _, choice := range p.Choices {
						if !slices.Contains(params[i].Choices, choice) {
							params[i].Choices = append(params[i].Choices, choice)
						}
					}
				default:
					// One takes any value: so does the tool.
					params[i].Choices = nil
				}
				continue
			}
			p.Required, p.Positional = false, 0
			params = append(params, p)
		}
	}
	t.Params = params
	return t, true
}

// within is whether a tool of a class may run a command of another: one of its own class or a
// lighter one (every tool reads; a delete settles a conflict by a change), so a tool never lowers
// the gate the daemon holds per command.
func within(tool, command protocol.Class) bool {
	return command == protocol.ClassRead || command == tool || (tool == protocol.ClassDelete && command == protocol.ClassChange)
}

// grammarOf is the search language of the first command used that takes a query of this name.
func grammarOf(cat map[string]protocol.Command, uses []string, name string) string {
	for _, n := range uses {
		for _, p := range cat[n].Params {
			if p.Kind == protocol.KindQuery && p.Name == name && p.Grammar != "" {
				return p.Grammar
			}
		}
	}
	return ""
}

// Call is one call of a tool: its arguments, and the daemon to run its commands on.
type Call struct {
	d       Daemon
	tool    Tool
	cats    *catalogs
	args    map[string]string
	cursor  pageCursor
	secrets protocol.Secrets
	use     func(string) string
	// known are the owner's accounts, once read in this call.
	known *accountBook
	// accountsRead is the account list as known was read from, until names is given it.
	accountsRead json.RawMessage
	// names resolves what this call names by name: each list read once in it.
	names *names.Resolver
	// reshape is what the tool makes of a result's payload before it is shaped (nil: nothing).
	reshape func(any) any
}

// catalogs is the daemon's catalog by command, as of the daemon last reached: one dialled anew
// (it restarted, perhaps a newer build) brings its own.
type catalogs struct {
	mu  sync.Mutex
	cat map[string]protocol.Command
}

func byName(list protocol.Catalog) map[string]protocol.Command {
	out := make(map[string]protocol.Command, len(list.Commands))
	for _, c := range list.Commands {
		out[c.Name] = c
	}
	return out
}

// command is a command as the daemon last reached catalogs it.
func (cs *catalogs) command(d Daemon, name string) protocol.Command {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if r, ok := d.(interface{ redialled() *protocol.Catalog }); ok {
		if fresh := r.redialled(); fresh != nil {
			cs.cat = byName(*fresh)
		}
	}
	return cs.cat[name]
}

func (c *Call) command(name string) protocol.Command { return c.cats.command(c.d, name) }

// Arg is an argument as the protocol's string ("" when not given): a bool as yes or no, a list
// of ids joined by commas.
func (c *Call) Arg(name string) string { return c.args[name] }

// Has is whether the argument was given.
func (c *Call) Has(name string) bool {
	_, ok := c.args[name]
	return ok
}

// Yes is whether a bool argument was given true.
func (c *Call) Yes(name string) bool { return c.args[name] == protocol.BoolYes }

// Int is an integer argument, or def when not given or not a number.
func (c *Call) Int(name string, def int) int {
	if n, err := strconv.Atoi(c.args[name]); err == nil {
		return n
	}
	return def
}

// Args are every argument given, a copy.
func (c *Call) Args() map[string]string {
	out := make(map[string]string, len(c.args))
	for k, v := range c.args {
		out[k] = v
	}
	return out
}

// ArgsFor are the arguments given that a command takes, as the daemon declares its params.
func (c *Call) ArgsFor(command string) map[string]string {
	out := map[string]string{}
	for _, p := range c.command(command).Params {
		if v, ok := c.args[p.Name]; ok {
			out[p.Name] = v
		}
	}
	return out
}

// Paged is whether the call carries a cursor: a later page of the command its first page ran.
func (c *Call) Paged() bool {
	p := c.cursor
	return p.Daemon != "" || p.Skip != 0 || p.Field != "" || p.Off != 0
}

var errNotUsed = errors.New("mcp: a tool ran a command it does not use")

// Run runs one of the tool's commands and answers its last event as it is.
func (c *Call) Run(ctx context.Context, command string, p map[string]string) (protocol.Event, error) {
	if !slices.Contains(c.tool.Uses, command) {
		return protocol.Event{}, fmt.Errorf("%w: %s runs %s", errNotUsed, c.tool.Name, command)
	}
	params, refused := c.resolved(ctx, command, p)
	if refused != nil {
		return *refused, nil
	}
	return c.d.Run(ctx, protocol.CommandRequest{Command: command, Params: params}, nil)
}

// Answer runs the command that pages for this call (the cursor's, when given) and answers it for
// an agent: framed, cut to the budget, and next set while more remains.
func (c *Call) Answer(ctx context.Context, command string, p map[string]string) *sdk.CallToolResult {
	return c.AnswerNamed(ctx, command, p, nil)
}

// AnswerNamed is Answer for a tool that calls some of the command's params by names of its own:
// names maps the command's to the tool's, so a fault the daemon names is named as the agent
// gave it.
func (c *Call) AnswerNamed(ctx context.Context, command string, p map[string]string, names map[string]string) *sdk.CallToolResult {
	if !slices.Contains(c.tool.Uses, command) {
		return failed(fmt.Sprintf("%v: %s runs %s", errNotUsed, c.tool.Name, command))
	}
	end, err := protocol.Event{}, error(nil)
	if params, refused := c.resolved(ctx, command, p); refused != nil {
		end = *refused
	} else {
		end, err = c.d.Run(ctx, protocol.CommandRequest{Command: command, Params: params, Cursor: c.cursor.Daemon}, nil)
	}
	if errors.Is(err, errUnknownOutcome) {
		return failed(errUnknownOutcome.Error() + ".")
	}
	secrets := c.secretsFor(command)
	if errors.Is(err, client.ErrMismatch) {
		return failed(err.Error() + ".")
	}
	if err != nil {
		return failed("the daemon did not answer: " + secrets.Text(err.Error()))
	}
	if own, ok := names[end.Param]; ok {
		end.Param = own
	}
	if size, ok := ended(ctx, c.d, end); ok {
		return said(fmt.Sprintf("This file is %d bytes, more than an agent is given here (%d at most). Nothing went wrong, "+
			"and nothing of it was given; read_mail with save saves it as a file instead.", size, protocol.TransferChunk))
	}
	trusted := trustedFields(slices.Concat(c.command(command).Trusted, end.Trusted))
	return answer(secrets.Event(end), c.cursor, trusted, c.use, func(v any) any { return c.prepare(ctx, v, trusted) })
}

// Shaped is an answer the tool made itself of what its commands said: payload framed but its
// trusted fields, and cut to the budget as a command's answer is.
func (c *Call) Shaped(ctx context.Context, payload any, text string, trusted []string) *sdk.CallToolResult {
	t := trustedFields(trusted)
	return answerPayload(payload, text, c.cursor, func(v any) any { return c.prepare(ctx, v, t) }, func(v any) any { return frame(v, t) })
}

// secretsFor are the secrets of a call to a command: the tool's own, and every argument the
// command takes as a secret, which a tool that merges its params may not mark itself.
func (c *Call) secretsFor(command string) protocol.Secrets {
	out := slices.Clone(c.secrets)
	for _, p := range c.command(command).Params {
		if v := c.args[p.Name]; p.Secret && v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// Failed is a tool error an agent reads: what it got wrong, and how to call it right.
func Failed(text string) *sdk.CallToolResult { return failed(text) }

// toolFor is the tool that runs a command, for an error that names the command to use instead.
func toolFor(tools []Tool, command string) string {
	for _, t := range tools {
		if slices.Contains(t.Uses, command) {
			return t.Name
		}
	}
	return strings.ReplaceAll(command, ".", "_")
}
