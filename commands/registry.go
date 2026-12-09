// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package commands

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// Request is what a handler is given: its resolved params, the cursor of a further page, and the
// account the params name.
type Request struct {
	Params  map[string]string
	Cursor  string
	Account string
	// DraftsOnly is the gate's answer for an account whose rule is drafts only: the command
	// saves a draft instead of sending, or refuses.
	DraftsOnly bool
	// Prepared is what the command's Prepare made, which its Accounts, Confirm and Run take, so
	// what the owner is asked about is what is done; nil when it has none or was not prepared.
	Prepared any
	// Writer is who writes (an agent through the MCP server, or a person), from the client's
	// name: it chooses a message's default signature and nothing else.
	Writer model.Writer
	// Owner is whether the command came on the owner's own connection: an app that links the
	// engine, or one of Outwright's own apps whose signature the operating system verified on the
	// socket. The gate never stops it; set by the transport alone, never from the request.
	Owner bool
	// Chosen is, on the owner's connection only (Owner), that the call carries the owner's answer
	// to an owner_choice.
	Chosen bool
	// Conn names the connection the command came on, set by the transport alone: what one
	// connection holds between calls (an upload) is bounded apart from another's.
	Conn string
}

// Sink is how a running handler reaches its client: a note on what it is doing, and an ordinary
// question to the client that submitted it. The gate's confirm never goes through a Sink.
type Sink interface {
	Progress(note string)
	Ask(ctx context.Context, q protocol.Ask) (protocol.Answer, error)
}

// Reporter is a Sink that can tell what a running command has found so far, before its result:
// a progress event carrying note and payload, to the client that submitted the command and every
// watcher of its job, as a progress note goes.
type Reporter interface {
	Report(note string, payload any)
}

// Confirmer is a Sink that can put a further question to the owner as the gate does (the
// verified Outwright apps, else the system alert), never to the client that submitted the
// command: nil on the owner's yes, a declined Failure on a no. A command asks it when what it
// learns while running needs the owner's own consent.
type Confirmer interface {
	Confirm(ctx context.Context, q protocol.Ask) error
}

// OwnerWaiter is a Sink whose job can wait on the owner while the owner does something outside
// the engine, such as signing in on a provider's page: WaitOnOwner marks the job waiting (reason
// says on what) until the function it returns is called, and a suspension neither waits for nor
// cancels a waiting job. The returned function goes back to running once the engine is no longer
// suspended (its store is closed until then), or ctx ends.
type OwnerWaiter interface {
	WaitOnOwner(ctx context.Context, reason string) (back func())
}

// Owner is a Sink that reaches the owner rather than whoever submitted the command: Outwright's
// own verified apps, and the submitting client when it said it can put questions to the owner
// (the CLI on a terminal). An agent is never asked or told. AskOwner waits for the first answer,
// parked while nobody can answer, until ctx ends or the question times out (declined); TellOwner
// shows a note and its payload to the owner alone, kept out of the job's replay, and is
// owner_needed when nobody can be told.
type Owner interface {
	AskOwner(ctx context.Context, q protocol.Ask) (protocol.Answer, error)
	TellOwner(ctx context.Context, note string, payload any) error
}

// Result is a handler's successful outcome: the payload, a short answer for a person, and the
// cursor of the next page while more remains.
type Result struct {
	Payload any
	Answer  string
	Next    string
	// Private is values in the answer or payload for the submitting client alone, such as a
	// passphrase made for the owner to write down: every other watcher of the job, and its
	// replay, has them hidden.
	Private []string
	// Trusted names fields of this answer that are ours beside the command's own Trusted, for an
	// answer whose text is the owner's only some of the time (a fresh message's).
	Trusted []string
	// Log is what the command adds to the daemon's line for it, as slog key and value pairs: ids,
	// codes and durations, never message text or secrets.
	Log []any
}

// Handler runs one command.
type Handler func(ctx context.Context, req Request, sink Sink) (Result, error)

// Spec is a catalogued command and its handler.
type Spec struct {
	protocol.Command
	Run Handler
	// Prepare, for a command whose question names what it will make (a message composed), makes
	// it once, before the gate: its value is the Request's Prepared for Accounts, Confirm and
	// Run. A Prepare that fails fails the command, and the owner is asked nothing.
	Prepare func(ctx context.Context, req Request) (any, error)
	// Confirm, for a command the gate may ask the owner about, says what will happen: the text
	// and the report the owner sees before answering (from which account, to whom). Without it
	// the owner is asked about the command's title.
	Confirm func(req Request) protocol.Ask
	// Accounts, for a command the gate may ask about, is the accounts it touches: those its ids
	// belong to, or the one its account param names. The gate applies the strictest standing
	// rule among them. Without it the command touches the account its account param names.
	Accounts func(ctx context.Context, req Request) ([]model.AccountID, error)
}

// GatedAs is a Prepare's value for a call the gate classes as this class rather than its command's
// own: one way of a command that drops the owner's data, where the others only change it.
type GatedAs protocol.Class

// GateClass is the class the gate applies to the call.
func (g GatedAs) GateClass() protocol.Class { return protocol.Class(g) }

// TheirsIsDelete is the Prepare of a conflict's resolve: keeping the server's version drops the
// owner's changes, so that call is gated as a delete; keeping the owner's is its command's class.
func TheirsIsDelete(_ context.Context, req Request) (any, error) {
	if req.Params["keep"] == "theirs" {
		return GatedAs(protocol.ClassDelete), nil
	}
	return nil, nil
}

// Failure is an error with a protocol code, for a handler that fails in a way a client tells
// apart (sign_in_needed, server_failed). Any other error is the command's <name>_failed.
type Failure struct {
	Code string
	Msg  string
	// Payload is the error event's payload, nil for none (an owner_choice's report).
	Payload json.RawMessage
	// Use is the command to use instead, by name; Param the param at fault. A message never
	// names a command or a param's wire name: each client says these in its own terms.
	Use   string
	Param string
}

func (f *Failure) Error() string { return f.Code + ": " + f.Msg }

// Fail makes a Failure.
func Fail(code, format string, args ...any) error {
	return &Failure{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// Guard is a check a composition puts before every command (Registry.Guard): a failure refuses the
// call before it prepares anything or the owner is asked anything, and before it runs.
type Guard func(cmd protocol.Command, req Request) error

// Registry is the catalog: every command a build has, added by its composition.
type Registry struct {
	specs map[string]Spec
	// guards are checked before every command, in the order given.
	guards []Guard
	// ended are told each connection that went (OnConnEnded); set while the catalog is made.
	ended []func(conn string)
}

// OnConnEnded has f told, by its id (Request.Conn), each connection that went: what a command
// holds for one (an upload under way) no one can name any more. Called while the catalog is made.
func (r *Registry) OnConnEnded(f func(conn string)) {
	if f != nil {
		r.ended = append(r.ended, f)
	}
}

// ConnEnded tells those OnConnEnded was given that the connection went; the transport calls it.
func (r *Registry) ConnEnded(conn string) {
	for _, f := range r.ended {
		f(conn)
	}
}

// NewRegistry is an empty catalog.
func NewRegistry() *Registry { return &Registry{specs: map[string]Spec{}} }

var classes = []protocol.Class{protocol.ClassRead, protocol.ClassChange, protocol.ClassSend, protocol.ClassDelete, protocol.ClassAccounts}

// catalogCommand is the commands command itself, answered by the transport.
var catalogCommand = protocol.Command{
	Name: protocol.CommandCatalog, Title: "Commands", Group: "Daemon",
	Summary: "List what this daemon can do.", Class: protocol.ClassRead, Read: true,
}

// Add catalogues a command. A composition is our own code, not input, so a duplicate, a reserved
// name, an unknown class or a missing handler is a programming error and panics at start.
func (r *Registry) Add(s Spec) {
	switch {
	case s.Name == "" || s.Run == nil:
		panic("commands: a command needs a name and a handler")
	case strings.HasPrefix(s.Name, protocol.ControlPrefix) || s.Name == protocol.CommandCatalog:
		panic(fmt.Sprintf("commands: %q is a reserved name", s.Name))
	case !slices.Contains(classes, s.Class):
		panic(fmt.Sprintf("commands: %q has no permission class", s.Name))
	case s.Read != (s.Class == protocol.ClassRead):
		panic(fmt.Sprintf("commands: %q is a read exactly when its class is read", s.Name))
	}
	if _, dup := r.specs[s.Name]; dup {
		panic(fmt.Sprintf("commands: %q added twice", s.Name))
	}
	// Every delete removes the owner's data; another class says so itself.
	s.Destructive = s.Destructive || s.Class == protocol.ClassDelete
	for _, g := range r.guards {
		s = guarded(s, g)
	}
	r.specs[s.Name] = s
}

// Guard puts g before every command, those catalogued already and those added after: the
// composition's check for what the open engine knows nothing of (the full build's Plus).
func (r *Registry) Guard(g Guard) {
	if g == nil {
		return
	}
	r.guards = append(r.guards, g)
	for name, s := range r.specs {
		r.specs[name] = guarded(s, g)
	}
}

// guarded is the spec with g checked first in its Prepare (before the gate asks the owner) and
// again in its Run (a call run without being prepared).
func guarded(s Spec, g Guard) Spec {
	cmd, run, prepare := s.Command, s.Run, s.Prepare
	s.Prepare = func(ctx context.Context, req Request) (any, error) {
		if err := g(cmd, req); err != nil {
			return nil, err
		}
		if prepare == nil {
			return nil, nil
		}
		return prepare(ctx, req)
	}
	s.Run = func(ctx context.Context, req Request, sink Sink) (Result, error) {
		if err := g(cmd, req); err != nil {
			return Result{}, err
		}
		return run(ctx, req, sink)
	}
	return s
}

// Catalog is the commands command's payload for this installation's plan. Every command is in
// every plan until plans gate any.
func (r *Registry) Catalog(plan string) protocol.Catalog {
	cmds := []protocol.Command{withLists(catalogCommand)}
	for _, s := range r.specs {
		c := withLists(s.Command)
		c.Available = true
		cmds = append(cmds, c)
	}
	slices.SortFunc(cmds, func(a, b protocol.Command) int {
		return cmp.Or(cmp.Compare(a.Group, b.Group), cmp.Compare(a.Title, b.Title), cmp.Compare(a.Name, b.Name))
	})
	names := slices.Collect(maps.Keys(r.specs))
	names = append(names, protocol.CommandCatalog, protocol.ControlJobs, protocol.ControlAttach, protocol.ControlCancel, protocol.ControlLeave, protocol.ControlStop)
	slices.Sort(names)
	return protocol.Catalog{Commands: cmds, Names: names}
}

func withLists(c protocol.Command) protocol.Command {
	c.Available = true
	if c.Trusted == nil {
		c.Trusted = []string{}
	}
	return c
}

// Lookup is the command catalogued under name.
func (r *Registry) Lookup(name string) (Spec, bool) {
	s, ok := r.specs[name]
	return s, ok
}

// Resolve finds a command and checks its params against what it declares: an undeclared key, a
// value of the wrong kind or a missing required param is resolve_failed. Defaults are filled in.
func (r *Registry) Resolve(name string, params map[string]string) (Spec, map[string]string, error) {
	s, ok := r.specs[name]
	if !ok {
		return Spec{}, nil, Fail(protocol.CodeUnknownCommand, "no command is named %q", name)
	}
	declared := map[string]protocol.Param{}
	for _, p := range s.Params {
		declared[p.Name] = p
	}
	out := map[string]string{}
	for k, v := range params {
		p, ok := declared[k]
		if !ok {
			return Spec{}, nil, &Failure{Code: protocol.CodeResolveFailed, Msg: "this command takes no such value", Param: k}
		}
		if err := checkKind(p, v); err != nil {
			return Spec{}, nil, &Failure{Code: protocol.CodeResolveFailed, Msg: err.Error(), Param: k}
		}
		out[k] = v
	}
	for _, p := range s.Params {
		if _, set := out[p.Name]; set {
			continue
		}
		if p.Required {
			return Spec{}, nil, &Failure{Code: protocol.CodeResolveFailed, Msg: "this is needed", Param: p.Name}
		}
		if p.Default != "" {
			out[p.Name] = p.Default
		}
	}
	return s, out, nil
}

func checkKind(p protocol.Param, v string) error {
	switch p.Kind {
	case protocol.KindInt:
		if _, err := strconv.Atoi(v); err != nil {
			return fmt.Errorf("not a whole number")
		}
	case protocol.KindBool:
		if v != protocol.BoolYes && v != protocol.BoolNo {
			return fmt.Errorf("not yes or no")
		}
	case protocol.KindDate:
		if _, err := time.Parse(time.DateOnly, v); err != nil {
			if _, err := time.Parse(time.RFC3339, v); err != nil {
				if _, err := time.Parse(protocol.WallTime, v); err != nil {
					return fmt.Errorf("not a date")
				}
			}
		}
	case protocol.KindID, protocol.KindIDs:
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("empty")
		}
	case protocol.KindObjects:
		// Only that it is a JSON list: reading its objects is the command's, which bounds their size
		// before it decodes them.
		if !strings.HasPrefix(strings.TrimSpace(v), "[") || !json.Valid([]byte(v)) {
			return fmt.Errorf("not a JSON list of objects")
		}
	}
	if len(p.Choices) > 0 && !slices.Contains(p.Choices, v) {
		return fmt.Errorf("not one of %s", strings.Join(p.Choices, ", "))
	}
	return nil
}
