// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// step is one named check of a scenario.
type step struct {
	name string
	run  func(t *testing.T)
}

// scenario runs its steps in order and stops at the first that fails.
func scenario(t *testing.T, steps ...step) {
	t.Helper()
	for _, s := range steps {
		if !t.Run(s.name, s.run) {
			return
		}
	}
}

func testConfig(t *testing.T, extra ...commands.Spec) Config {
	t.Helper()
	home := shortHome(t)
	reg := commands.NewRegistry()
	reg.Add(commands.About("0.1.0", "open", home))
	for _, s := range extra {
		reg.Add(s)
	}
	return Config{Home: home, Version: "0.1.0", Plan: "open", Registry: reg}
}

func newTestServer(t *testing.T, extra ...commands.Spec) *Server {
	t.Helper()
	s, err := New(testConfig(t, extra...))
	if err != nil {
		t.Fatal(err)
	}
	s.pause = runtime.Gosched
	return s
}

// serving runs Listen on cfg until the test ends, and answers the server and Listen's result.
func serving(t *testing.T, cfg Config) (*Server, <-chan error) {
	t.Helper()
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.graceOver, s.pause = make(chan struct{}), runtime.Gosched
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		done <- s.Listen(ctx)
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-wait.Timeout():
			t.Error("Serve did not stop")
		}
	})
	return s, done
}

func listen(t *testing.T, cfg Config) <-chan error {
	t.Helper()
	_, done := serving(t, cfg)
	return done
}

func waitForSocket(t *testing.T, home string) {
	t.Helper()
	wait.Until(t, "the socket", func() bool {
		nc, err := net.Dial("unix", SocketPath(home))
		if err == nil {
			_ = nc.Close()
		}
		return err == nil
	})
}

func named(name string) clientOpt {
	return func(_ *testClient, r *acp.InitializeRequest) {
		r.ClientInfo = &acp.Implementation{Name: name, Version: "1"}
	}
}

func without(types ...string) clientOpt {
	return func(_ *testClient, r *acp.InitializeRequest) {
		r.Meta = map[string]any{protocol.MetaBroadcasts: true, protocol.MetaWithout: types}
	}
}

type discard struct{}

func (discard) Write(b []byte) (int, error) { return len(b), nil }

// The commands the scenarios run.

// blocking is a change command that says it started and then runs until it is cancelled.
var blocking = commands.Spec{
	Command: protocol.Command{Name: "test.block", Title: "Block", Group: "Test", Class: protocol.ClassChange,
		Params: []protocol.Param{{Name: "account", Kind: protocol.KindID}}},
	Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
		sink.Progress("started")
		<-ctx.Done()
		return commands.Result{}, ctx.Err()
	},
}

// asking is a change command that puts an ordinary question and answers with the reply.
var asking = commands.Spec{
	Command: protocol.Command{Name: "test.ask", Title: "Ask", Group: "Test", Class: protocol.ClassChange},
	Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
		sink.Progress("asking")
		a, err := sink.Ask(ctx, protocol.Ask{Text: "Which folder?", Options: []string{"Inbox", "Archive"}})
		if err != nil {
			return commands.Result{}, err
		}
		return commands.Result{Answer: a.Text}, nil
	},
}

// readSpec is a read that runs fn.
func readSpec(name string, fn func(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error)) commands.Spec {
	return commands.Spec{
		Command: protocol.Command{Name: name, Title: name, Group: "Test", Class: protocol.ClassRead, Read: true,
			Params: []protocol.Param{{Name: "password", Kind: protocol.KindString, Secret: true}}},
		Run: fn,
	}
}

// gated is a command that waits for release (or its cancel), then answers: a read, or a change (a job).
func gated(name string, read bool, release <-chan struct{}) commands.Spec {
	class := protocol.ClassChange
	if read {
		class = protocol.ClassRead
	}
	return commands.Spec{
		Command: protocol.Command{Name: name, Title: "Gated", Group: "Test", Class: class, Read: read},
		Run: func(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return commands.Result{Answer: "done"}, nil
		},
	}
}

// handTicker is one keepAlive's ticker, fired by hand; stopped closes when keepAlive stops it.
type handTicker struct {
	ch      chan time.Time
	stopped chan struct{}
}

// handTicks are the alive tickers a server started, in order, each fired by the test.
type handTicks struct {
	mu   sync.Mutex
	made []handTicker
}

func tickByHand(s *Server) *handTicks {
	k := &handTicks{}
	s.aliveTicks = func(time.Duration) (<-chan time.Time, func()) {
		h := handTicker{ch: make(chan time.Time), stopped: make(chan struct{})}
		k.mu.Lock()
		k.made = append(k.made, h)
		k.mu.Unlock()
		var once sync.Once
		return h.ch, func() { once.Do(func() { close(h.stopped) }) }
	}
	return k
}

func (k *handTicks) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.made)
}

func (k *handTicks) nth(t *testing.T, i int) handTicker {
	t.Helper()
	wait.Until(t, "a command's alive ticker", func() bool { return k.count() > i })
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.made[i]
}

func (k *handTicks) fire(t *testing.T, i int) {
	t.Helper()
	select {
	case k.nth(t, i).ch <- time.Now():
	case <-wait.Timeout():
		t.Fatalf("ticker %d's tick was never taken", i)
	}
}

func countAlive(evs []protocol.Event) int {
	n := 0
	for _, e := range evs {
		if e.Type == protocol.TypeAlive {
			n++
		}
	}
	return n
}

func jobsOf(t *testing.T, c *testClient) []Snapshot {
	t.Helper()
	_, end := c.run(protocol.CommandRequest{Command: protocol.ControlJobs})
	var p struct {
		Jobs []Snapshot `json:"jobs"`
	}
	if err := json.Unmarshal(end.Payload, &p); err != nil {
		t.Fatalf("jobs payload %s: %v", end.Payload, err)
	}
	return p.Jobs
}

func stateOf(t *testing.T, c *testClient, id string) JobState {
	t.Helper()
	for _, j := range jobsOf(t, c) {
		if j.ID == id {
			return j.State
		}
	}
	return ""
}

func (c *testClient) control(name string, params map[string]string) protocol.Event {
	c.t.Helper()
	_, end := c.run(protocol.CommandRequest{Command: name, Params: params})
	return end
}

func isBroadcastOf(typ string) func(protocol.Event) bool {
	return func(e protocol.Event) bool { return e.Type == typ }
}

func (c *testClient) gotBroadcast(typ string) bool {
	return slices.ContainsFunc(c.gotBroadcasts(), isBroadcastOf(typ))
}

func jobEvents(c *testClient, id string) []string {
	var out []string
	for _, e := range c.gotBroadcasts() {
		var p jobPayload
		if e.Type == protocol.TypeJob && json.Unmarshal(e.Payload, &p) == nil && p.Job == id {
			out = append(out, p.Event)
		}
	}
	return out
}

func logLines(c *testClient) (tail, live []string) {
	for _, e := range c.gotBroadcasts() {
		var p logsPayload
		if e.Type != protocol.TypeLogs || json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		for _, l := range p.Lines {
			if p.Tail {
				tail = append(tail, l.Msg)
			} else {
				live = append(live, l.Msg)
			}
		}
	}
	return tail, live
}

// world is the one server the scenario's steps share, with the commands they run.
type world struct {
	s       *Server
	logs    *recorder
	active  atomic.Int64
	ticks   *handTicks
	release map[string]chan struct{}
	free    map[string]func() // lets the command of that name go; safe to call twice
}

// gatedSpecs are the commands that wait for their release, by name, and whether they are reads.
var gatedSpecs = []struct {
	name string
	read bool
}{{"quiet", true}, {"slowjob", false}, {"briefread", true}, {"briefjob", false}, {"heldread", true},
	{"short", true}, {"long", true}, {"flight", true}}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{logs: &recorder{}, release: map[string]chan struct{}{}, free: map[string]func(){}}
	report := func(_ context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
		sink.(commands.Reporter).Report("found one", map[string]any{"found": []string{"m1"}, "seen": req.Params["password"]})
		return commands.Result{Answer: "done"}, nil
	}
	reportJob := readSpec("test.report_job", report)
	reportJob.Class, reportJob.Read = protocol.ClassChange, false
	stubborn := commands.Spec{
		Command: protocol.Command{Name: "test.stubborn", Title: "Stubborn", Group: "Test", Class: protocol.ClassChange},
		Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			<-w.release["stubborn"]
			return commands.Result{Answer: "sent"}, nil
		},
	}
	w.release["stubborn"] = make(chan struct{})
	w.free["stubborn"] = closing(w.release["stubborn"])
	t.Cleanup(w.free["stubborn"])
	specs := []commands.Spec{blocking, asking, stubborn, reportJob,
		readSpec("test.report_read", report),
		readSpec("test.boom", func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			var m map[string]int
			m["x"]++ // a nil map write: a panic, as hostile input could cause
			return commands.Result{}, nil
		}),
		readSpec("test.signin", func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			return commands.Result{}, commands.Fail(protocol.CodeSignInNeeded, "account a1")
		}),
		readSpec("test.logged", func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			return commands.Result{Answer: "read", Log: []any{"account", "a1", "body", "fetched", "fetch_ms", int64(12)}}, nil
		}),
		readSpec("test.large", func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			return commands.Result{Payload: map[string]string{"text": strings.Repeat("a", 2<<10)}}, nil
		}),
		readSpec("test.huge", func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			return commands.Result{Payload: map[string]string{"text": strings.Repeat("<b>", 8<<10)}}, nil
		}),
		{
			Command: protocol.Command{Name: "test.writer", Title: "Writer", Group: "Test", Class: protocol.ClassChange},
			Run: func(_ context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
				return commands.Result{Payload: map[string]bool{"agent": req.Writer.Agent}}, nil
			},
		},
		{
			Command: protocol.Command{Name: "test.chatty", Title: "Chatty", Group: "Test", Class: protocol.ClassChange},
			Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
				for range 1500 { // more notes than the client's queue holds, and 400 KiB beyond maxQueued
					sink.Progress(strings.Repeat("n", 256))
				}
				<-ctx.Done()
				return commands.Result{}, ctx.Err()
			},
		},
	}
	for _, g := range gatedSpecs {
		w.release[g.name] = make(chan struct{})
		w.free[g.name] = closing(w.release[g.name])
		t.Cleanup(w.free[g.name])
		specs = append(specs, gated("test."+g.name, g.read, w.release[g.name]))
	}
	cfg := testConfig(t, specs...)
	cfg.Log = slog.New(w.logs)
	cfg.Active = func() { w.active.Add(1) }
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.pause = runtime.Gosched
	s.maxQueued = 64 << 10
	s.maxLine = 16 << 10
	s.writeTimeout = 2 * wait.Limit // a client is dropped for falling behind, never for a slow write
	w.ticks = tickByHand(s)
	w.s = s
	return w
}

// jobWhere waits until the job's state is want, polling through daemon.jobs.
func jobWhere(t *testing.T, c *testClient, id string, want JobState) {
	t.Helper()
	wait.Until(t, "the job to be "+string(want), func() bool { return stateOf(t, c, id) == want })
}

func TestTheServerAnswersAndRunsJobs(t *testing.T) {
	w := newWorld(t)
	s := w.s
	yes := func(text string) clientOpt {
		return answering(func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: text}, true })
	}
	scenario(t,
		step{"the handshake says version, plan and owner; the catalog lists sorted; about answers", func(t *testing.T) {
			c := dial(t, s)
			if c.init.AgentInfo == nil || c.init.AgentInfo.Version != "0.1.0" || c.init.AgentInfo.Name != protocol.DaemonName || c.init.Meta[protocol.MetaPlan] != "open" {
				t.Fatalf("handshake %+v %v", c.init.AgentInfo, c.init.Meta)
			}
			if owner, _ := c.init.Meta[protocol.MetaOwner].(bool); owner {
				t.Error("an unverified socket client is not the owner's")
			}
			var cat protocol.Catalog
			if err := json.Unmarshal(c.control(protocol.CommandCatalog, nil).Payload, &cat); err != nil ||
				!slices.Contains(cat.Names, "about") || !slices.IsSorted(cat.Names) {
				t.Fatalf("catalog %v %v", cat.Names, err)
			}
			end := c.control("about", nil)
			var about commands.AboutPayload
			if err := json.Unmarshal(end.Payload, &about); err != nil || about.Version != "0.1.0" || end.JobID == "" {
				t.Fatalf("about %+v %v", end, err)
			}
			if w.active.Load() == 0 {
				t.Error("a command run did not tell the composition the owner is active")
			}
		}},
		step{"a failure answers a code, a panic fails only its command, and an unknown call is told so", func(t *testing.T) {
			c := dial(t, s)
			sess, _, err := c.send(wait.Context(t), `{"params":{}}`)
			if evs := c.sessionEvents(sess); err != nil || len(evs) != 1 || evs[0].Code != protocol.CodeInvalidInput {
				t.Fatalf("a request without a command: %+v %v", evs, err)
			}
			for _, tc := range []struct {
				req  protocol.CommandRequest
				code string
			}{
				{protocol.CommandRequest{Command: "about", Params: map[string]string{"x": "1"}}, protocol.CodeResolveFailed},
				{protocol.CommandRequest{Command: "mail.teleport"}, protocol.CodeUnknownCommand},
				{protocol.CommandRequest{Command: "daemon.reboot"}, protocol.CodeUnknownCommand},
				{protocol.CommandRequest{Command: "test.boom"}, protocol.FailedCode("test.boom")},
				{protocol.CommandRequest{Command: "test.signin"}, protocol.CodeSignInNeeded},
				{protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": "nope"}}, protocol.CodeUnknownJob},
				{protocol.CommandRequest{Command: protocol.ControlCancel, Params: map[string]string{"id": "nope"}}, protocol.CodeUnknownJob},
			} {
				if _, end := c.run(tc.req); end.Code != tc.code {
					t.Errorf("%s: got %+v, want %s", tc.req.Command, end, tc.code)
				}
			}
			_, err = c.conn.CallExtension(wait.Context(t), "_ow/teleport", map[string]any{})
			var re *acp.RequestError
			if !errors.As(err, &re) || re.Code != -32601 {
				t.Errorf("an unknown method: %v", err)
			}
			if end := c.control("about", nil); end.Type != protocol.TypeResult {
				t.Fatalf("the daemon stopped answering: %+v", end)
			}
			// An answer that fits a line comes whole; one that does not fails its command, not the connection.
			if end := c.control("test.large", nil); end.Type != protocol.TypeResult || !strings.Contains(string(end.Payload), strings.Repeat("a", 2<<10)) {
				t.Fatalf("a large answer: %s %s", end.Type, end.Code)
			}
			if end := c.control("test.huge", nil); end.Type != protocol.TypeError || end.Code != protocol.CodeTooLarge {
				t.Fatalf("a huge answer: %s %s", end.Type, end.Code)
			}
			if end := c.control("about", nil); end.Type != protocol.TypeResult {
				t.Fatalf("after it: %+v", end)
			}
		}},
		step{"a report reaches the client before the result with the secret out of it, and the command's fields are on its log line", func(t *testing.T) {
			const secret = "s3cr3t-Zq9!"
			c := dial(t, s)
			for _, name := range []string{"test.report_read", "test.report_job"} {
				events, end := c.run(protocol.CommandRequest{Command: name, Params: map[string]string{"password": secret}})
				var told []protocol.Event
				for _, e := range events[:len(events)-1] {
					if e.Type == protocol.TypeProgress && e.Payload != nil {
						told = append(told, e)
					}
				}
				if end.Type != protocol.TypeResult || len(told) != 1 || told[0].JobID != end.JobID ||
					!strings.Contains(string(told[0].Payload), `"m1"`) || strings.Contains(string(told[0].Payload), secret) {
					t.Errorf("%s told %+v before %+v", name, told, end)
				}
			}
			if end := c.control("test.logged", nil); end.Type != protocol.TypeResult {
				t.Fatalf("%+v", end)
			}
			var line map[string]string
			for _, r := range w.logs.named("command") {
				if r["command"] == "test.logged" {
					line = r
				}
			}
			if line == nil || line["account"] != "a1" || line["body"] != "fetched" || line["fetch_ms"] != "12" || line["outcome"] != "done" || line["ms"] == "" {
				t.Fatalf("the command's line %v", line)
			}
			// A short secret is hidden only as a whole value, a long one wherever it stands.
			spec := commands.Spec{Command: protocol.Command{Params: []protocol.Param{{Name: "password", Secret: true}}}}
			vals := secretValues(spec, commands.Request{Params: map[string]string{"password": "e"}})
			payload, _ := json.Marshal(map[string]any{"password": "e", "note": "the very best", "list": []string{"e", "seen"}})
			e := scrubEvent(protocol.Event{Msg: "e", Answer: "kept the account", Payload: payload}, vals)
			var got map[string]any
			if err := json.Unmarshal(e.Payload, &got); err != nil || e.Msg != hidden || e.Answer != "kept the account" || got["password"] != hidden || got["note"] != "the very best" {
				t.Errorf("event %+v, payload %v %v", e, got, err)
			}
			if long := scrubAsk(protocol.Ask{Text: "Use hunter2x now?"}, []string{"hunter2x"}); long.Text != "Use "+hidden+" now?" {
				t.Errorf("a long secret inside a text: %q", long.Text)
			}
		}},
		step{"the MCP server's connection writes as an agent and no other client does", func(t *testing.T) {
			for name, want := range map[string]bool{protocol.ClientMCP: true, "outwright": false, "": false} {
				var opts []clientOpt
				if name != "" {
					opts = append(opts, named(name))
				}
				end := dial(t, s, opts...).control("test.writer", nil)
				if got := strings.Contains(string(end.Payload), `"agent":true`); got != want {
					t.Errorf("%q: agent %v, want %v", name, got, want)
				}
			}
		}},
		step{"a running command says it is alive every tick, read or job, and nothing comes after its end", func(t *testing.T) {
			c := dial(t, s)
			for _, name := range []string{"quiet", "slowjob"} {
				base := w.ticks.count()
				p := c.start(protocol.CommandRequest{Command: "test." + name})
				for range 3 {
					w.ticks.fire(t, base)
				}
				wait.Until(t, "three alive events", func() bool { return countAlive(c.sessionEvents(p.session)) == 3 })
				w.free[name]()
				if end := p.end(); end.Type != protocol.TypeResult || countAlive(c.sessionEvents(p.session)) != 3 {
					t.Fatalf("%s: %+v", name, end)
				}
			}
		}},
		step{"an alive tick racing a command's end never comes after its terminal event", func(t *testing.T) {
			c := dial(t, s)
			base := w.ticks.count()
			var sessions []acp.SessionId
			for i := range 12 {
				p := c.start(protocol.CommandRequest{Command: []string{"test.briefread", "test.briefjob"}[i%2]})
				h := w.ticks.nth(t, base+i)
				go func() {
					select {
					case h.ch <- time.Now():
					case <-h.stopped:
					}
				}()
				select {
				case w.release[[]string{"briefread", "briefjob"}[i%2]] <- struct{}{}:
				case <-wait.Timeout():
					t.Fatalf("command %d never ran", i)
				}
				p.end()
				wait.Until(t, "the alive ticker to stop", func() bool { return isClosed(h.stopped) })
				sessions = append(sessions, p.session)
			}
			c.control("about", nil) // what a stopped ticker sent is queued before this answer
			for _, sess := range sessions {
				if evs := c.sessionEvents(sess); len(evs) == 0 || !protocol.Terminal(evs[len(evs)-1]) {
					t.Fatalf("an event after the end: %+v", evs)
				}
			}
		}},
		step{"a held engine is not at work on a command waiting for release, and two prompts on a session keep their own alive", func(t *testing.T) {
			c := dial(t, s)
			base := w.ticks.count()
			s.Hold()
			p := c.start(protocol.CommandRequest{Command: "test.heldread"})
			wait.Until(t, "the command to wait for the release", func() bool { return s.WaitingRelease() == 1 })
			if n := w.ticks.count(); n != base {
				t.Fatalf("%d alive tickers while held", n-base)
			}
			s.Release()
			w.ticks.fire(t, base)
			wait.Until(t, "an alive event once released", func() bool { return countAlive(c.sessionEvents(p.session)) > 0 })
			w.free["heldread"]()
			p.end()

			sess, err := c.conn.NewSession(context.Background(), acp.NewSessionRequest{Cwd: "/", McpServers: []acp.McpServer{}})
			if err != nil {
				t.Fatal(err)
			}
			prompt := func(name string) chan error {
				done := make(chan error, 1)
				b, _ := json.Marshal(protocol.CommandRequest{Command: name})
				go func() {
					_, err := c.conn.Prompt(context.Background(), acp.PromptRequest{SessionId: sess.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(string(b))}})
					done <- err
				}()
				return done
			}
			base = w.ticks.count()
			short := prompt("test.short")
			w.ticks.fire(t, base)
			wait.Until(t, "the short one alive", func() bool { return countAlive(c.sessionEvents(sess.SessionId)) > 0 })
			long := prompt("test.long")
			w.ticks.nth(t, base+1)
			w.free["short"]()
			if err := wait.Recv(t, "the short prompt's end", short); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				w.ticks.fire(t, base+1)
			}
			w.free["long"]()
			if err := wait.Recv(t, "the long prompt's end", long); err != nil {
				t.Fatal(err)
			}
			evs := c.sessionEvents(sess.SessionId)
			first := slices.IndexFunc(evs, protocol.Terminal)
			if first < 0 || countAlive(evs[first:]) < 3 {
				t.Fatalf("the long one went quiet once the short one ended: %+v", evs)
			}
		}},
		step{"jobs: a read is none; running and parked are listed; attach answers a parked question and refuses an interactive job", func(t *testing.T) {
			c := dial(t, s) // answers no question, so the asking job parks
			before := len(jobsOf(t, c))
			c.control("about", nil)
			if len(jobsOf(t, c)) != before {
				t.Fatal("a read is a job")
			}
			running := c.start(protocol.CommandRequest{Command: "test.block"})
			runID := running.jobID()
			parked := c.start(protocol.CommandRequest{Command: "test.ask"})
			parkID := parked.jobID()
			jobWhere(t, c, parkID, StateWaiting)
			if got := stateOf(t, c, runID); got != StateRunning {
				t.Fatalf("running job is %q", got)
			}
			for _, j := range jobsOf(t, c) {
				if j.ID == parkID && (j.Reason == "" || !j.Interactive) {
					t.Fatalf("parked job %+v", j)
				}
			}
			b := dial(t, s, yes("Archive"))
			if end := b.control(protocol.ControlAttach, map[string]string{"id": runID}); end.Code != protocol.CodeNotAttachable {
				t.Fatalf("attach to an interactive job: %+v", end)
			}
			evs, end := b.run(protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": parkID}})
			if end.Type != protocol.TypeResult || end.Answer != "Archive" || end.JobID != parkID ||
				!slices.ContainsFunc(evs, func(e protocol.Event) bool { return e.Type == protocol.TypeAsk && e.Question == "Which folder?" }) {
				t.Fatalf("attach to the parked job: %+v", end)
			}
			if got := parked.end(); got.Answer != "Archive" {
				t.Fatalf("the submitter got %+v", got)
			}
			// Cancel answers a snapshot and ends the submitter's command.
			var snap Snapshot
			if err := json.Unmarshal(b.control(protocol.ControlCancel, map[string]string{"id": runID}).Payload, &snap); err != nil || snap.ID != runID || snap.State != StateCancelled {
				t.Fatalf("cancel: %+v %v", snap, err)
			}
			if got := running.end(); got.Code != protocol.FailedCode("test.block") {
				t.Fatalf("the submitter got %+v", got)
			}
		}},
		step{"leave cancels only this connection's jobs, and a disconnect cancels its interactive ones", func(t *testing.T) {
			a, b := dial(t, s), dial(t, s)
			mine := a.start(protocol.CommandRequest{Command: "test.block"}).jobID()
			theirs := b.start(protocol.CommandRequest{Command: "test.block"}).jobID()
			var p struct {
				Cancelled []string `json:"cancelled"`
			}
			if err := json.Unmarshal(a.control(protocol.ControlLeave, nil).Payload, &p); err != nil || !slices.Equal(p.Cancelled, []string{mine}) {
				t.Fatalf("leave: %v %v", p, err)
			}
			jobWhere(t, b, mine, StateCancelled)
			if got := stateOf(t, b, theirs); got != StateRunning {
				t.Fatalf("the other connection's job is %q", got)
			}
			running := b.start(protocol.CommandRequest{Command: "test.block"}).jobID()
			parked := b.start(protocol.CommandRequest{Command: "test.ask"}).jobID()
			jobWhere(t, a, parked, StateWaiting)
			_ = b.nc.Close()
			for _, id := range []string{theirs, running, parked} {
				jobWhere(t, a, id, StateCancelled)
			}
		}},
		step{"finished jobs are evicted by age and count, a running one never, and a send that went out is done though a cancel came", func(t *testing.T) {
			tb := newTable()
			now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
			tb.now = func() time.Time { return now }
			old := tb.add("test.x", true, nil)
			tb.finish(old, StateDone)
			now = now.Add(keepFinished + time.Minute)
			recent := tb.add("test.x", true, nil)
			tb.finish(recent, StateDone)
			running := tb.add("test.x", true, nil)
			tb.evict()
			if tb.get(old.id) != nil || tb.get(recent.id) == nil || tb.get(running.id) == nil {
				t.Fatal("only a finished job older than keepFinished goes")
			}
			for range maxFinished + 5 {
				tb.finish(tb.add("test.x", true, nil), StateDone)
			}
			tb.evict()
			tb.mu.Lock()
			finished := 0
			for _, j := range tb.jobs {
				if j.finished() {
					finished++
				}
			}
			tb.mu.Unlock()
			if finished != maxFinished || tb.get(running.id) == nil {
				t.Fatalf("%d finished jobs held, want %d", finished, maxFinished)
			}

			a, b := dial(t, s), dial(t, s)
			p := a.start(protocol.CommandRequest{Command: "test.stubborn"})
			var id string
			wait.Until(t, "the job", func() bool {
				for _, j := range jobsOf(t, b) {
					if j.Command == "test.stubborn" {
						id = j.ID
					}
				}
				return id != ""
			})
			cancelled := make(chan struct{})
			go func() {
				b.control(protocol.ControlCancel, map[string]string{"id": id})
				close(cancelled)
			}()
			wait.Until(t, "the cancel to land", func() bool {
				j := s.jobs.get(id)
				j.mu.Lock()
				defer j.mu.Unlock()
				return j.cancelled
			})
			w.free["stubborn"]()
			wait.Recv(t, "the cancel to answer", cancelled)
			if end := p.end(); end.Type != protocol.TypeResult || stateOf(t, b, id) != StateDone {
				t.Fatalf("a send that went out: %+v", end)
			}
		}},
		step{"a cancel before its command starts stops it, a late one ends no later command, and an old one expires", func(t *testing.T) {
			now := time.Now()
			c := &conn{s: s, now: func() time.Time { return now }}
			ctx, done := c.running("s1", context.Background())
			defer done()
			c.cancelSession("s2")
			ctx2, done2 := c.running("s2", context.Background())
			defer done2()
			if ctx.Err() != nil || !errors.Is(ctx2.Err(), context.Canceled) {
				t.Fatalf("an early cancel: other %v, own %v", ctx.Err(), ctx2.Err())
			}
			_, done3 := c.running("s3", context.Background())
			done3()
			c.cancelSession("s3") // crossed the answer on the wire
			ctx4, done4 := c.running("s3", context.Background())
			defer done4()
			c.cancelSession("s4")
			now = now.Add(earlyCancelLife + time.Second)
			ctx5, done5 := c.running("s4", context.Background())
			defer done5()
			if ctx4.Err() != nil || ctx5.Err() != nil {
				t.Fatalf("a late or an old cancel ended a command: %v %v", ctx4.Err(), ctx5.Err())
			}
		}},
		step{"a question goes to a submitter that said it can answer and not to one that did not; a job's broadcasts follow its waiting", func(t *testing.T) {
			c := dial(t, s, yes("Inbox"))
			parked := c.start(protocol.CommandRequest{Command: "test.ask"}) // no expect_owner
			id := parked.jobID()
			jobWhere(t, c, id, StateWaiting)
			if n := len(asksOf(c)); n != 0 {
				t.Fatalf("a client that cannot ask the owner was asked %d times", n)
			}
			if end := c.askOwner(); end.Answer != "Inbox" {
				t.Fatalf("a submitter that can answer: %+v", end)
			}
			in := dial(t, s, withBroadcasts())
			bid := in.start(protocol.CommandRequest{Command: "test.ask"}).jobID()
			jobWhere(t, in, bid, StateWaiting)
			dial(t, s, yes("Inbox")).control(protocol.ControlAttach, map[string]string{"id": bid})
			wait.Until(t, "the job to end", func() bool { return slices.Contains(jobEvents(in, bid), jobEnded) })
			if got := jobEvents(in, bid); !slices.Equal(got, []string{jobStarted, jobWaiting, jobResumed, jobEnded}) {
				t.Fatalf("job broadcasts %v", got)
			}
			c.control(protocol.ControlCancel, map[string]string{"id": id})
		}},
		step{"broadcasts reach only those opted in, with no job id, no params and a log tail first", func(t *testing.T) {
			s.log.Info("before", "job", "j0")
			in, out := dial(t, s, withBroadcasts()), dial(t, s)
			s.Broadcast(protocol.Event{Type: protocol.TypeMail, JobID: "leaked", Payload: json.RawMessage(`{"account":"a1"}`)})
			wait.Until(t, "the mail broadcast", func() bool { return in.gotBroadcast(protocol.TypeMail) })
			out.control("about", nil)
			if len(out.gotBroadcasts()) != 0 {
				t.Fatalf("a client that did not opt in got %+v", out.gotBroadcasts())
			}
			p := in.start(protocol.CommandRequest{Command: "test.block", Params: map[string]string{"account": "a-secret-1"}})
			id := p.jobID()
			in.control(protocol.ControlCancel, map[string]string{"id": id})
			p.end()
			wait.Until(t, "the job to end", func() bool { return slices.Contains(jobEvents(in, id), jobEnded) })
			for _, e := range in.gotBroadcasts() {
				if e.JobID != "" || strings.Contains(string(e.Payload), "a-secret-1") {
					t.Errorf("a broadcast leaks: %+v", e)
				}
			}
			s.log.Info("after")
			wait.Until(t, "a live log line", func() bool { _, live := logLines(in); return slices.Contains(live, "after") })
			if tail, _ := logLines(in); !slices.Contains(tail, "before") {
				t.Errorf("the log's tail %v", tail)
			}
			if first := in.gotBroadcasts()[0]; first.Type != protocol.TypeLogs {
				t.Errorf("the first broadcast is %s, not the log's tail", first.Type)
			}
		}},
		step{"a client may leave out job and logs broadcasts and no other; a sticky one reaches a later subscriber", func(t *testing.T) {
			quiet := dial(t, s, without(protocol.TypeJob, protocol.TypeLogs, protocol.TypeMail))
			p := quiet.start(protocol.CommandRequest{Command: "test.block"})
			id := p.jobID()
			s.log.Info("after quiet")
			quiet.control(protocol.ControlCancel, map[string]string{"id": id})
			p.end()
			s.Broadcast(protocol.Event{Type: protocol.TypeMail, Payload: json.RawMessage(`{"account":"a1"}`)})
			wait.Until(t, "the mail broadcast", func() bool { return quiet.gotBroadcast(protocol.TypeMail) })
			for _, e := range quiet.gotBroadcasts() {
				if e.Type == protocol.TypeJob || e.Type == protocol.TypeLogs {
					t.Fatalf("got %v, a client without job and logs", types(quiet.gotBroadcasts()))
				}
			}
			sync := func(account, state string) protocol.Event {
				return protocol.Event{Type: protocol.TypeSync, Payload: json.RawMessage(`{"account":"` + account + `","state":"` + state + `"}`)}
			}
			s.BroadcastSticky("a1", sync("a1", "syncing"))
			s.BroadcastSticky("a1", sync("a1", "synced"))
			s.BroadcastSticky("a2", sync("a2", "offline"))
			s.BroadcastSticky("a3", sync("a3", "error"))
			s.DropSticky("a3")
			late := dial(t, s, withBroadcasts())
			late.control("about", nil)
			var got []string
			for _, e := range late.gotBroadcasts() {
				if e.Type == protocol.TypeSync {
					got = append(got, string(e.Payload))
				}
			}
			slices.Sort(got)
			if want := []string{string(sync("a1", "synced").Payload), string(sync("a2", "offline").Payload)}; !slices.Equal(got, want) {
				t.Errorf("sticky: got %v, want %v", got, want)
			}
		}},
		step{"a client that stops reading freezes nothing: a listener or a submitter is dropped once it is too far behind", func(t *testing.T) {
			// The earlier steps' clients still listen, and one may leave meanwhile: the raw client is
			// listening once there is one that was not there before, whatever their number.
			before := s.listeners()
			nc := s.Pipe(t.Context())
			t.Cleanup(func() { _ = nc.Close() })
			init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"_meta":{"ow_broadcasts":true}}}` + "\n"
			if _, err := nc.Write([]byte(init)); err != nil {
				t.Fatal(err)
			}
			wait.Until(t, "the raw client to be listening", func() bool {
				return slices.ContainsFunc(s.listeners(), func(c *conn) bool { return !slices.Contains(before, c) })
			})
			payload := json.RawMessage(`{"pad":"` + strings.Repeat("x", 4096) + `"}`)
			wait.Returns(t, "broadcasting to a client that stopped reading", func() {
				for range 40 {
					s.Broadcast(protocol.Event{Type: protocol.TypeMail, Payload: payload})
				}
			})
			wait.Returns(t, "the listener to be dropped", func() { _, _ = io.Copy(io.Discard, nc) })

			stall := make(chan struct{})
			t.Cleanup(closing(stall))
			dial(t, s, stalled(stall)).start(protocol.CommandRequest{Command: "test.chatty"})
			other := dial(t, s)
			chattyIn := func(state JobState) func() bool {
				return func() bool {
					for _, j := range jobsOf(t, other) {
						if j.Command == "test.chatty" && j.State == state {
							return true
						}
					}
					return false
				}
			}
			wait.Until(t, "the stalled client's job to cancel", chattyIn(StateCancelled))
			if end := other.control("about", nil); end.Type != protocol.TypeResult {
				t.Fatalf("another client's command: %+v", end)
			}
		}},
		step{"the debug lines stay out of the log the broadcast carries", func(t *testing.T) {
			cfg := testConfig(t)
			cfg.Log = slog.New(slog.NewTextHandler(discard{}, &slog.HandlerOptions{Level: slog.LevelInfo}))
			own, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			own.log.Debug("hidden")
			own.log.Info("shown")
			var msgs []string
			for _, l := range own.feed.tail() {
				msgs = append(msgs, l.Msg)
			}
			if slices.Contains(msgs, "hidden") || !slices.Contains(msgs, "shown") {
				t.Fatalf("feed %v", msgs)
			}
		}},
		step{"a second daemon leaves the first, a stale socket is replaced, and the socket is the owner's alone", func(t *testing.T) {
			cfg := testConfig(t)
			if err := os.MkdirAll(cfg.Home, 0o755); err != nil {
				t.Fatal(err)
			}
			// A socket a crashed daemon left behind: bound, then its listener gone without unlinking.
			l, err := net.Listen("unix", SocketPath(cfg.Home))
			if err != nil {
				t.Fatal(err)
			}
			l.(*net.UnixListener).SetUnlinkOnClose(false)
			_ = l.Close()
			listen(t, cfg)
			waitForSocket(t, cfg.Home)
			if err := wait.Recv(t, "the second daemon's return", listen(t, cfg)); !errors.Is(err, ErrRunning) {
				t.Fatalf("second daemon: %v", err)
			}
			if end := dialSocket(t, cfg.Home).control("about", nil); end.Type != protocol.TypeResult {
				t.Fatalf("the first daemon stopped answering: %+v", end)
			}
			fi, err := os.Stat(SocketPath(cfg.Home))
			di, err2 := os.Stat(cfg.Home)
			if err != nil || err2 != nil || fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
				t.Fatalf("socket %v, home %v (%v %v)", fi, di, err, err2)
			}
			t.Setenv("OUTWRIGHT_HOME", "/somewhere/else")
			if h, err := DefaultHome(); err != nil || h != "/somewhere/else" {
				t.Fatalf("default home %q %v", h, err)
			}
		}},
		step{"a held home lock is served on and keeps others out; nothing is served until BeforeAccept returns, and a failure of it stops the daemon", func(t *testing.T) {
			cfg := testConfig(t)
			if err := os.MkdirAll(cfg.Home, 0o700); err != nil {
				t.Fatal(err)
			}
			lock, err := LockHome(cfg.Home)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := LockHome(cfg.Home); !errors.Is(err, ErrRunning) {
				t.Fatalf("a second lock: %v", err)
			}
			cfg.Lock = lock
			reached, release := make(chan struct{}), make(chan struct{})
			letGo := closing(release)
			t.Cleanup(letGo)
			cfg.BeforeAccept = func(ctx context.Context) error {
				close(reached)
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil
			}
			own, _ := serving(t, cfg)
			wait.Recv(t, "BeforeAccept to run", reached)
			if own.accepting.Load() {
				t.Fatal("accepting while BeforeAccept ran")
			}
			letGo()
			waitForSocket(t, cfg.Home)
			if end := dialSocket(t, cfg.Home).control("about", nil); end.Type != protocol.TypeResult || !own.accepting.Load() {
				t.Fatalf("after BeforeAccept: %+v", end)
			}
			failing := testConfig(t)
			boom := errors.New("boom")
			failing.BeforeAccept = func(context.Context) error { return boom }
			if err := wait.Recv(t, "Serve's return", listen(t, failing)); !errors.Is(err, boom) {
				t.Fatalf("got %v", err)
			}
		}},
	)
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func types(evs []protocol.Event) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e.Type)
	}
	return out
}

// askOwner runs test.ask as a client that said it can answer.
func (c *testClient) askOwner() protocol.Event {
	c.t.Helper()
	_, end := c.run(protocol.CommandRequest{Command: "test.ask", ExpectOwner: true})
	return end
}
