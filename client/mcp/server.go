// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/protocol"
)

// Daemon is what the shim needs of a daemon connection.
type Daemon interface {
	Catalog(ctx context.Context) (protocol.Catalog, error)
	Run(ctx context.Context, req protocol.CommandRequest, on func(protocol.Event)) (protocol.Event, error)
	DaemonVersion() string
}

var _ Daemon = (*client.Client)(nil)

// Serve is outwright mcp: an MCP server on in and out, each tool call passed to the daemon as
// its command. It holds nothing of its own. dial connects to the daemon, at the start and again
// whenever the connection has ended (the daemon restarted). When its executable is replaced on
// disk (Outwright updated), it moves to the new one keeping the client's session, and tells the
// client its tools changed; each step of a move is written to the move log in home as well.
func Serve(ctx context.Context, dial func(context.Context) (*client.Client, error), in io.Reader, out io.Writer, home string) error {
	res := takeResume(in)
	r, err := newRedialer(ctx, func(ctx context.Context) (conn, error) { return dial(ctx) })
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	sw := ownSwitcher()
	if sw != nil && home != "" {
		sw.say = sayBoth(filepath.Join(home, moveLogName))
	}
	return run(ctx, func(ctx context.Context) (*sdk.Server, error) { return newServer(ctx, r) }, in, out, res, sw)
}

func serve(ctx context.Context, d Daemon, in io.Reader, out io.Writer) error {
	return run(ctx, func(ctx context.Context) (*sdk.Server, error) { return newServer(ctx, d) }, in, out, nil, nil)
}

func newServer(ctx context.Context, d Daemon) (*sdk.Server, error) {
	return newServerWith(ctx, d, registered())
}

// NewServer is the MCP server Serve runs, offering the registered tools over d: for a test of a
// build's tools against a daemon of its own.
func NewServer(ctx context.Context, d Daemon) (*sdk.Server, error) { return newServer(ctx, d) }

// serverConfig is what a test sets on a server: the sizes the shim cuts answers at.
type serverConfig struct {
	// budget is the most characters one answer carries; zero is answerBudget.
	budget int
}

type serverOption func(*serverConfig)

// withBudget has the server cut its answers into pages of n characters.
func withBudget(n int) serverOption { return func(c *serverConfig) { c.budget = n } }

// newServerWith is the server offering those of tools the daemon can serve. The tools and their
// schemas are those of the daemon reached at the start, as a client keeps the list it read once;
// a call is run by the catalog of the daemon it reaches (a restart may bring a newer build).
func newServerWith(ctx context.Context, d Daemon, tools []Tool, opts ...serverOption) (*sdk.Server, error) {
	var cfg serverConfig
	for _, o := range opts {
		o(&cfg)
	}
	list, err := d.Catalog(ctx)
	if err != nil {
		return nil, fmt.Errorf("mcp: the daemon's catalog: %w", err)
	}
	cat := byName(list)
	cats := &catalogs{cat: cat}
	var offered []Tool
	for _, t := range tools {
		ft, ok := t.forCatalog(cat)
		if !ok || (t.Offered != nil && !t.Offered(ctx, d)) {
			continue
		}
		offered = append(offered, ft)
	}
	use := func(command string) string { return toolFor(offered, command) }
	srv := sdk.NewServer(&sdk.Implementation{Name: "outwright", Title: "Outwright", Version: d.DaemonVersion()},
		&sdk.ServerOptions{Instructions: instructionsFor(offered), Logger: slog.New(slog.DiscardHandler),
			// The tools change when a new build takes the session over (Serve), so the client is
			// told it may be sent their change.
			Capabilities: &sdk.ServerCapabilities{Logging: &sdk.LoggingCapabilities{}, Tools: &sdk.ToolCapabilities{ListChanged: true}}})
	for _, t := range offered {
		srv.AddTool(sdkTool(t), handler(d, t, cats, use, cfg.budget))
	}
	return srv, nil
}

// handler reads one tool call's arguments and has the tool do its job.
func handler(d Daemon, t Tool, cats *catalogs, use func(string) string, budget int) sdk.ToolHandler {
	declared := map[string]protocol.Param{}
	for _, p := range agentParams(t.Params) {
		declared[p.Name] = p
	}
	return func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		if t.Offered != nil && !t.Offered(ctx, d) {
			return said(cmp.Or(t.Refusal, "This tool is not offered here. Nothing was done.")), nil
		}
		p, cursor, err := params(req.Params.Arguments, declared)
		if err != nil {
			return failed("invalid arguments: " + err.Error()), nil
		}
		var secrets protocol.Secrets
		for name, v := range p {
			if declared[name].Secret && v != "" {
				secrets = append(secrets, v)
			}
		}
		pc, ok := readCursor(cursor, callKey(t.Name, p))
		if !ok {
			return failed(errOtherCursor + "."), nil
		}
		pc.budget = budget
		return t.Call(ctx, &Call{d: d, tool: t, cats: cats, args: p, cursor: pc, secrets: secrets, use: use}), nil
	}
}

// ended is, for an answer that offers a file as a download (too large to come inline), the
// file's size, after the download is ended by reading its last piece: an agent is given no file
// in pieces of a transfer, which are far over its budget, and the daemon holds nothing for it.
func ended(ctx context.Context, d Daemon, end protocol.Event) (int, bool) {
	var offer struct {
		Download string `json:"download"`
		Size     int    `json:"size"`
	}
	if end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &offer) != nil || offer.Download == "" {
		return 0, false
	}
	if offer.Size > 0 {
		_, _ = d.Run(ctx, protocol.CommandRequest{Command: "transfer.download",
			Params: map[string]string{"download": offer.Download, "offset": strconv.Itoa(offer.Size - 1)}}, nil)
	}
	return offer.Size, true
}

// answer is the tool result of the daemon's last event; use names the tool that runs a command.
// prep makes a result's payload what an agent is given (nil: as it is).
func answer(end protocol.Event, pc pageCursor, trusted map[string]bool, use func(string) string, prep func(any) any) *sdk.CallToolResult {
	switch {
	case end.Type == protocol.TypeResult:
		return result(end, pc, trusted, prep)
	case end.Code == protocol.CodeDeclined:
		return said(declined(end.Msg))
	case end.Code == protocol.CodeRefused:
		return said("Refused: the owner does not let agents do this here. Nothing was done.")
	default:
		text := end.Code + ": " + end.Msg
		if end.Param != "" {
			text += fmt.Sprintf(" (the property %q)", end.Param)
		}
		if end.Use != "" {
			text += " Use the tool " + use(end.Use) + " instead."
		}
		return failed(text)
	}
}

// declined is what an agent is told of a decline, by the daemon's reason: a no is final, while a
// question nobody answered may not have been seen.
func declined(msg string) string {
	switch msg {
	case protocol.DeclinedSaidNo:
		return "Declined: the owner said no. Nothing was done; do not try again unless they ask."
	case protocol.DeclinedNoAnswer:
		return "Declined: the owner did not answer in time and may not have seen it. Nothing was done; ask them before trying again."
	default:
		return "Declined: " + msg + ". Nothing was done; do not try again unless they ask."
	}
}

// said is a tool result that is not a failure.
func said(text string) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}, StructuredContent: map[string]any{"answer": text}}
}

func failed(text string) *sdk.CallToolResult {
	return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: text}}}
}

// result shapes a result: the answer, the payload with every string but the trusted framed, and next,
// cut to the budget at a whole item when it is larger, and within one item when that alone is.
func result(end protocol.Event, pc pageCursor, trusted map[string]bool, prep func(any) any) *sdk.CallToolResult {
	var payload any
	if len(end.Payload) > 0 && json.Unmarshal(end.Payload, &payload) != nil {
		return failed("the daemon's answer could not be read")
	}
	if prep != nil && payload != nil {
		payload = prep(payload)
	}
	return shape(payload, end.Answer, end.Next, pc, func(v any) any { return frame(v, trusted) })
}

// answerPayload is a result a tool made itself, shaped as a command's: made what an agent is given
// by prep (nil: as it is), and framed by frameIt.
func answerPayload(payload any, text string, pc pageCursor, prep, frameIt func(any) any) *sdk.CallToolResult {
	b, err := json.Marshal(payload)
	if err != nil {
		return failed("the answer could not be made")
	}
	var generic any
	if json.Unmarshal(b, &generic) != nil {
		return failed("the answer could not be made")
	}
	if prep != nil {
		generic = prep(generic)
	}
	return shape(generic, text, "", pc, frameIt)
}

// shape is a payload framed but its trusted fields, with the answer and next, cut to the budget.
func shape(payload any, answerText, daemonNext string, pc pageCursor, frameIt func(any) any) *sdk.CallToolResult {
	// Every cursor given out is the shim's, the daemon's next page in it, so it goes on only for
	// this call.
	if daemonNext != "" {
		daemonNext = pageCursor{Call: pc.Call, Daemon: daemonNext}.String()
	}
	limit := pc.limit()
	end := struct{ Answer, Next string }{answerText, daemonNext}
	render := func(payload any, next string) (string, map[string]any) {
		sc := map[string]any{}
		var b strings.Builder
		if end.Answer != "" {
			sc["answer"] = end.Answer
			b.WriteString(end.Answer + "\n\n")
		}
		if payload != nil {
			framed := frameIt(payload)
			sc["result"] = framed
			b.WriteString(encode(framed))
		}
		if next != "" {
			sc["next"] = next
			b.WriteString("\n\nMore remains: call again with cursor " + next)
		}
		return b.String(), sc
	}
	items, set, paged := list(payload)
	if !paged {
		text, sc := render(payload, end.Next)
		if len(text) <= limit {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}, StructuredContent: sc}
		}
		// An object with no list (an attachment's bytes) is one item, its largest field given in
		// pieces.
		obj, isObject := payload.(map[string]any)
		if !isObject {
			return failed(tooLarge)
		}
		items, set = []any{obj}, func(n []any) any {
			if len(n) == 0 {
				return map[string]any{}
			}
			return n[0]
		}
	}
	all := items
	items = items[min(pc.Skip, len(items)):]
	if pc.Off > 0 && len(items) > 0 {
		items = slices.Clone(items)
		items[0] = piece(items[0], pc.Field, pc.Off, -1)
	}
	text, sc := render(set(items), end.Next)
	if len(text) <= limit {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}, StructuredContent: sc}
	}
	// The most whole items that fit, found by halving.
	lo, hi := 0, len(items)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		t, _ := render(set(items[:mid]), (pageCursor{Call: pc.Call, Daemon: pc.Daemon, Skip: pc.Skip + mid}).String())
		if len(t) <= limit {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	if lo > 0 {
		text, sc = render(set(items[:lo]), (pageCursor{Call: pc.Call, Daemon: pc.Daemon, Skip: pc.Skip + lo}).String())
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}, StructuredContent: sc}
	}
	// Not even the first fits: its largest field, a text or a list, is given in pieces, the most
	// that fit.
	first := all
	if len(items) == 0 || pc.Skip >= len(first) {
		return failed(tooLarge)
	}
	whole := first[pc.Skip]
	field := pc.Field
	if pc.Off == 0 {
		field = largestField(whole)
	}
	size, ok := fieldSize(whole, field)
	if field == "" || !ok || pc.Off >= size {
		return failed(tooLarge)
	}
	cutAt := func(n int) (string, map[string]any) {
		cur := pageCursor{Call: pc.Call, Daemon: pc.Daemon, Skip: pc.Skip, Field: field, Off: n}
		next := cur.String()
		if n >= size {
			// The last piece: the item after it is next, or the daemon's next page.
			next = end.Next
			if pc.Skip+1 < len(first) {
				next = (pageCursor{Call: pc.Call, Daemon: pc.Daemon, Skip: pc.Skip + 1}).String()
			}
		}
		return render(set([]any{piece(whole, field, pc.Off, n)}), next)
	}
	lo, hi = pc.Off, size
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if t, _ := cutAt(fit(whole, field, mid)); len(t) <= limit {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	best := fit(whole, field, lo)
	if best <= pc.Off {
		return failed(tooLarge)
	}
	text, sc = cutAt(best)
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}, StructuredContent: sc}
}

const tooLarge = "The answer is too large to give in one piece; ask for less (a smaller limit, a narrower search)."

// encode is JSON as an agent reads it: indented, and with < and > as they are, so the frame
// around untrusted text is the frame the instructions name.
func encode(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	_ = enc.Encode(v)
	return strings.TrimRight(b.String(), "\n")
}
