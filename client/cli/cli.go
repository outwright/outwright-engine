// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/client/mcp"
	"github.com/outwright/outwright-engine/protocol"
)

// Version is the CLI's build version, set by the release with -ldflags.
var Version = "dev-local"

// The exit codes.
const (
	exitDone     = 0
	exitFailed   = 1
	exitUsage    = 2
	exitDeclined = 3
)

// Conn is what the CLI needs of a daemon connection.
type Conn interface {
	Catalog(ctx context.Context) (protocol.Catalog, error)
	Run(ctx context.Context, req protocol.CommandRequest, on func(protocol.Event)) (protocol.Event, error)
	Jobs(ctx context.Context) ([]protocol.JobSnapshot, error)
	Attach(ctx context.Context, id string, on func(protocol.Event)) (protocol.Event, error)
	Cancel(ctx context.Context, id string) (protocol.JobSnapshot, error)
	Settings(ctx context.Context, req protocol.SettingsRequest) (protocol.SettingsResponse, error)
	DaemonVersion() string
	Plan() string
	Close() error
}

// dialMode is what a dial is for.
type dialMode int

const (
	// dialCommand runs a command: the daemon is started when none runs, replaced when stale.
	dialCommand dialMode = iota
	// dialStatus only asks a running daemon.
	dialStatus
	// dialJobControl lists, follows or cancels jobs, on whatever daemon runs, stale or not.
	dialJobControl
)

// env is how the CLI reaches the daemon: dial and stop.
type env struct {
	dial func(ctx context.Context, mode dialMode) (Conn, error)
	// stop stops the daemon (client.StopWith): force now, whenDone once its jobs end.
	stop func(force, whenDone bool) error
	ask  client.AskFunc
	// mcp serves MCP on stdin and stdout; an agent answers no question, so it dials without ask.
	mcp func(ctx context.Context) error
	// secret reads a secret, such as a password, from the terminal without echo; nil reads a
	// line of the input as it comes.
	secret func(ctx context.Context) (string, error)
}

// readSecret reads a secret: from the terminal without echo, else one line of the input.
func (e env) readSecret(ctx context.Context, stdin io.Reader) (string, error) {
	if e.secret != nil {
		return e.secret(ctx)
	}
	return readLine(stdin)
}

// Main runs the outwright command line and answers its exit code: 0 done, 1 failed, 2 usage,
// 3 declined or refused.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	home, err := protocol.DefaultHome()
	if err != nil {
		fmt.Fprintln(stderr, "outwright:", err)
		return exitFailed
	}
	e := env{stop: func(force, whenDone bool) error { return client.StopWith(home, force, whenDone) }}
	if f, ok := stdin.(*os.File); ok && isTerminal(f) {
		e.ask = terminalAsk(stdin, stderr)
		e.secret = func(ctx context.Context) (string, error) { return readHidden(ctx, f) }
	}
	e.dial = func(ctx context.Context, mode dialMode) (Conn, error) {
		opts := []client.Option{client.WithVersion(Version)}
		switch mode {
		case dialStatus:
			opts = append(opts, client.NoStart())
		case dialJobControl:
			opts = append(opts, client.JobControl())
		}
		if e.ask != nil {
			opts = append(opts, client.WithAsk(e.ask))
		}
		return client.Dial(ctx, home, opts...)
	}
	e.mcp = func(ctx context.Context) error {
		return mcp.Serve(ctx, func(ctx context.Context) (*client.Client, error) {
			return client.Dial(ctx, home, client.WithVersion(Version), client.WithClientName(protocol.ClientMCP))
		}, stdin, stdout, home)
	}
	return e.main(args, stdin, stdout, stderr)
}

// flagsEnd is where the words that may be flags end: the words from there on are a value.
func flagsEnd(args []string, literal int) int {
	if literal < 0 || literal > len(args) {
		return len(args)
	}
	return literal
}

func (e env) main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	asJSON := false
	raw := slices.Clone(args)
	args = slices.DeleteFunc(slices.Clone(args), func(a string) bool {
		if a == "--json" {
			asJSON = true
			return true
		}
		return false
	})
	if len(args) == 1 && args[0] == "--version" {
		fmt.Fprintln(stdout, "outwright", Version)
		return exitDone
	}
	if word, ok := ownHelpAsked(args); ok {
		fmt.Fprint(stdout, ownHelp[word])
		return exitDone
	}
	args, importing, err := takeImportFile(args)
	if err != nil {
		fmt.Fprintln(stderr, "outwright:", err)
		return exitUsage
	}
	// The daemon's jobs: daemon jobs, daemon attach <job>, daemon cancel <job>.
	jobControl := len(args) == 2 && args[0] == "daemon" && args[1] == "jobs" ||
		len(args) == 3 && args[0] == "daemon" && (args[1] == "attach" || args[1] == "cancel")
	if jobControl {
		args = args[1:]
	} else if len(args) > 0 && args[0] == "daemon" && !(len(args) > 1 && args[1] == "forget") {
		// daemon forget is the daemon's own command (accounts.forget), sent below as any other.
		what, force, whenDone, ok := daemonArgs(args[1:])
		if !ok {
			fmt.Fprintln(stderr, daemonUsage)
			return exitUsage
		}
		return e.daemon(ctx, what, force, whenDone, stdout, stderr)
	}
	if len(args) == 1 && args[0] == "mcp" && e.mcp != nil {
		if err := e.mcp(ctx); err != nil {
			fmt.Fprintln(stderr, "outwright mcp:", err)
			return exitFailed
		}
		return exitDone
	}
	if len(args) > 0 && args[0] == "settings" && !settingsArgs(args) {
		fmt.Fprintln(stderr, settingsUsage)
		return exitUsage
	}
	mode := dialCommand
	if jobControl {
		mode = dialJobControl
	}
	conn, err := e.dial(ctx, mode)
	if err != nil {
		failedFor(err, stdout, stderr)
		return exitFailed
	}
	defer conn.Close()
	r := renderer{out: stdout, err: stderr, json: asJSON, args: args}
	if f, ok := stderr.(*os.File); ok && isTerminal(f) {
		r.terminal = true
	}
	switch {
	case len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h":
		cat, err := conn.Catalog(ctx)
		if err != nil {
			return r.fail(err)
		}
		if len(args) == 2 {
			if g, ok := groupNamed(cat, args[1]); ok {
				wordHelp(stdout, cat, g, args[1])
				return exitDone
			}
		}
		if len(args) > 1 {
			at := find(cat, args[1:])
			if at.cmd == nil {
				fmt.Fprintf(stderr, "outwright: no command %q; outwright help lists them\n", strings.Join(args[1:], " "))
				return exitUsage
			}
			commandHelp(stdout, at)
			return exitDone
		}
		topHelp(stdout, cat)
		return exitDone
	case jobControl && args[0] == "jobs":
		jobs, err := conn.Jobs(ctx)
		if err != nil {
			return r.fail(err)
		}
		// The catalog names a job by the command a person runs.
		if cat, err := conn.Catalog(ctx); err == nil {
			r.cat = cat
		}
		r.jobs(jobs)
		return exitDone
	case args[0] == "settings":
		return runSettings(ctx, conn, args, r)
	case jobControl:
		if args[0] == "cancel" {
			snap, err := conn.Cancel(ctx, args[1])
			if err != nil {
				return r.fail(err)
			}
			r.jobs([]protocol.JobSnapshot{snap})
			return exitDone
		}
		end, err := conn.Attach(ctx, args[1], r.progress)
		if err != nil {
			return r.fail(err)
		}
		return r.end(end)
	}
	cat, err := conn.Catalog(ctx)
	if err != nil {
		return r.fail(err)
	}
	r.cat = cat
	// An account's setting that accounts.set does not take is set through the settings.
	if len(args) >= 5 && args[0] == "accounts" && args[1] == "set" && !strings.HasPrefix(args[2], "-") &&
		!strings.HasPrefix(args[3], "-") && !takesSetting(cat, args[3]) {
		return runAccountSetting(ctx, conn, args, r)
	}
	// What follows the setting word of a command that sets one is its value, whatever it looks like:
	// the flags are only those before it.
	literal := -1
	if at := literalFrom(cat, raw); at >= 0 {
		head := slices.DeleteFunc(slices.Clone(raw[:at]), func(a string) bool { return a == "--json" })
		r.json = slices.Contains(raw[:at], "--json")
		args, literal = append(head, raw[at:]...), len(head)
		r.args = args
	}
	// A group's word with --help, or alone when it is no command, is the group's help.
	if g, ok := groupNamed(cat, args[0]); ok && (len(args) == 2 && wantsHelp(args[1:]) || len(args) == 1 && find(cat, args).cmd == nil) {
		wordHelp(stdout, cat, g, args[0])
		return exitDone
	}
	if at := find(cat, args); at.cmd != nil && wantsHelp(args[at.words:flagsEnd(args, literal)]) {
		commandHelp(stdout, at)
		return exitDone
	}
	// setup export and attachment write the file the daemon answers, read in pieces: --out and
	// --force are the CLI's own.
	cmd := find(cat, args).cmd
	writesFile := cmd != nil && (fileWriters[cmd.Name] || cmd.CLIFile != nil)
	var out outFile
	if writesFile {
		if args, out, err = takeOutFile(args); err != nil {
			fmt.Fprintln(stderr, "outwright:", err)
			return exitUsage
		}
		out.errOut = stderr
	}
	// The mail is the last week's unless --since says from when, or all: the CLI's own option.
	var since time.Time
	if cmd != nil && cmd.Name == "mail.list" {
		if args, since, err = takeSince(args); err != nil {
			fmt.Fprintln(stderr, "outwright: mail:", err)
			return exitUsage
		}
		if args, err = takeFilterFlags(args); err != nil {
			fmt.Fprintln(stderr, "outwright: mail:", err)
			return exitUsage
		}
	}
	at, req, secrets, err := parse(cat, args)
	if err != nil {
		fmt.Fprintln(stderr, "outwright:", err)
		return exitUsage
	}
	if err := resolveNames(ctx, conn, cat, at, req.Params); err != nil {
		fmt.Fprintln(stderr, "outwright:", err)
		return exitUsage
	}
	if writesFile {
		if err := out.check(req.Command); err != nil {
			fmt.Fprintln(stderr, "outwright:", err)
			return exitUsage
		}
	}
	if at.cmd != nil && at.cmd.Name == req.Command {
		req = routed(cat, at.cmd, req)
	}
	if req.Command == "mail.write" {
		if err := textFromInput(req.Params, stdin); err != nil {
			fmt.Fprintln(stderr, "outwright:", err)
			return exitUsage
		}
	}
	if signIn, ok := signInInstead(ctx, conn, cat, req); ok {
		req, secrets = signIn, nil
	}
	if req.Command == "setup.import" && importing != nil {
		// The file goes in pieces before anything is asked, as an upload setup.import takes.
		token, err := uploadFile(ctx, conn, importing)
		if err != nil {
			fmt.Fprintln(stderr, "outwright: setup import:", err)
			return exitFailed
		}
		req.Params["upload"] = token
	}
	// Files too large to go inline go up in pieces first, each named by its upload.
	if err := uploadLarge(ctx, conn, cat, &req); err != nil {
		fmt.Fprintln(stderr, "outwright:", err)
		return exitFailed
	}
	for _, p := range secrets {
		if _, set := req.Params[p.Name]; set {
			continue
		}
		fmt.Fprintf(stderr, "%s: ", cmp.Or(p.Help, p.Name))
		value, err := e.readSecret(ctx, stdin)
		fmt.Fprintln(stderr)
		if err != nil || value == "" && p.Required {
			fmt.Fprintln(stderr, "outwright: nothing was typed, so nothing was done")
			return exitFailed
		}
		if p.Twice && value != "" {
			fmt.Fprint(stderr, "Once more, to be sure: ")
			again, err := e.readSecret(ctx, stdin)
			fmt.Fprintln(stderr)
			if err != nil || again != value {
				fmt.Fprintln(stderr, "outwright: the two did not match, so nothing was done")
				return exitFailed
			}
		}
		if value != "" {
			req.Params[p.Name] = value
		}
	}
	r.command = req.Command
	end, err := conn.Run(ctx, req, r.progress)
	if err != nil {
		return r.fail(err)
	}
	// An event's command turned back because it is a meeting goes as the meeting's.
	if end.Type == protocol.TypeError && req.Command == at.cmd.Name {
		if target := rerouted(at.cmd, end.Code); target != "" {
			req = sentTo(cat, req, target)
			r.command = req.Command
			if end, err = conn.Run(ctx, req, r.progress); err != nil {
				return r.fail(err)
			}
		}
	}
	// A list is printed whole, every page of it, or as many rows as --limit asks for.
	limit := 0
	if slices.ContainsFunc(args, func(a string) bool { return a == "--limit" || strings.HasPrefix(a, "--limit=") }) {
		limit, _ = strconv.Atoi(req.Params["limit"])
	}
	if end, err = wholeListSince(ctx, conn, req, end, max(limit, 0), since); err != nil {
		return r.fail(err)
	}
	if writesFile && end.Type == protocol.TypeResult {
		written, err := true, error(nil)
		switch req.Command {
		case "setup.export":
			err = out.writeExport(ctx, conn, end, stdout, asJSON)
		case "mail.attachment":
			written, err = out.writeAttachment(ctx, conn, end, stdout, asJSON)
		default:
			if file := at.cmd.CLIFile; file != nil {
				err = out.writeFile(end, *file, stdout, asJSON)
			}
		}
		if err != nil {
			fmt.Fprintln(stderr, "outwright:", err)
			return exitFailed
		}
		if written {
			return exitDone
		}
	}
	// Reading a message marks it read, as opening it does in the app.
	if req.Command == "mail.read" && end.Type == protocol.TypeResult && req.Params["id"] != "" {
		mark := protocol.CommandRequest{Command: "mail.mark", Params: map[string]string{"ids": req.Params["id"], "read": protocol.BoolYes}}
		if marked, err := conn.Run(ctx, mark, nil); err != nil || marked.Type != protocol.TypeResult {
			fmt.Fprintln(stderr, "outwright: the message could not be marked read")
		}
	}
	if !r.json && (namesAnAccount(end.Payload) || namesACalendar(r.command, end.Payload) || r.command == "sync.refresh") {
		r.accounts = accountsByID(ctx, conn)
	}
	if !r.json && r.command == "accounts.list" && workInFolders(end.Payload) {
		r.folders = foldersByID(ctx, conn)
	}
	if !r.json && namesACalendar(r.command, end.Payload) {
		r.calendars = calendarNames(ctx, conn, r.accounts)
	}
	if !r.json && end.Type == protocol.TypeResult && (r.command == "contacts.get" || cards[r.command]) && namesABook(end.Payload) {
		r.books = bookNames(ctx, conn)
	}
	code := r.end(end)
	// An account is shown with its settings.
	if req.Command == "accounts.get" && end.Type == protocol.TypeResult && !r.json {
		showAccountSettings(ctx, conn, req.Params["id"], r)
	}
	return code
}

// signInInstead is accounts add for an address whose provider signs in in the browser, as the
// daemon tells it: accounts.signin, which opens the browser, instead of asking for a password.
// Servers given by hand are the owner's own, and a daemon without the commands asks nothing.
func signInInstead(ctx context.Context, conn Conn, cat protocol.Catalog, add protocol.CommandRequest) (protocol.CommandRequest, bool) {
	if add.Command != "accounts.add" || add.Params["imap"] != "" || add.Params["smtp"] != "" ||
		!available(cat, "accounts.provider") || !available(cat, "accounts.signin") {
		return add, false
	}
	email := add.Params["email"]
	end, err := conn.Run(ctx, protocol.CommandRequest{Command: "accounts.provider", Params: map[string]string{"email": email}}, nil)
	var found struct {
		Provider string `json:"provider"`
		OAuth    bool   `json:"oauth"`
	}
	if err != nil || end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &found) != nil || !found.OAuth {
		return add, false
	}
	return protocol.CommandRequest{Command: "accounts.signin", Params: map[string]string{"email": email, "provider": found.Provider}}, true
}

// available is whether the catalog has the command, available in this plan.
func available(cat protocol.Catalog, name string) bool {
	return slices.ContainsFunc(cat.Commands, func(c protocol.Command) bool { return c.Name == name && c.Available })
}

func (e env) daemon(ctx context.Context, what string, force, whenDone bool, stdout, stderr io.Writer) int {
	if what == "stop" || what == "restart" {
		if err := e.stop(force, whenDone); err != nil {
			failedFor(err, stdout, stderr)
			return exitFailed
		}
		if whenDone {
			if what == "restart" {
				fmt.Fprintln(stdout, "Outwright restarts once what it is doing is done.")
			} else {
				fmt.Fprintln(stdout, "Outwright stops once what it is doing is done.")
			}
			return exitDone
		}
		if what == "stop" {
			fmt.Fprintln(stdout, "Stopped.")
			return exitDone
		}
		// Restarted as any command starts it.
		conn, err := e.dial(ctx, dialCommand)
		if err != nil {
			failedFor(err, stdout, stderr)
			return exitFailed
		}
		defer conn.Close()
		fmt.Fprintf(stdout, "Restarted: Outwright %s is running (%s).\n", conn.DaemonVersion(), conn.Plan())
		return exitDone
	}
	conn, err := e.dial(ctx, dialStatus)
	switch {
	case errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED):
		fmt.Fprintln(stdout, "Outwright is not running; any command starts it.")
		return exitFailed
	case err != nil:
		fmt.Fprintln(stderr, "outwright:", err)
		return exitFailed
	}
	defer conn.Close()
	fmt.Fprintf(stdout, "Outwright %s is running (%s).\n", conn.DaemonVersion(), conn.Plan())
	return exitDone
}

// exitFor is a terminal event's exit code.
func exitFor(e protocol.Event) int {
	switch {
	case e.Type == protocol.TypeResult:
		return exitDone
	case e.Code == protocol.CodeDeclined || e.Code == protocol.CodeRefused:
		return exitDeclined
	default:
		return exitFailed
	}
}

// terminalAsk answers an ordinary question, or a setup question for the owner, on the terminal.
func terminalAsk(stdin io.Reader, stderr io.Writer) client.AskFunc {
	in := bufio.NewReader(stdin)
	swedish := swedishTerminal()
	return func(_ context.Context, q protocol.Ask) (protocol.Answer, error) {
		if q.Kind == protocol.KindSetup {
			return askSetup(in, stderr, q, swedish)
		}
		fmt.Fprintln(stderr, q.Text)
		if len(q.Options) > 0 {
			fmt.Fprintf(stderr, "(%s) ", strings.Join(q.Options, ", "))
		}
		line, err := in.ReadString('\n')
		if err != nil && line == "" {
			return protocol.Answer{}, errors.New("no answer")
		}
		return protocol.Answer{Text: strings.TrimSpace(line)}, nil
	}
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
