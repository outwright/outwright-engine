// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/compose/composetest"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
)

// memSecrets is the phone's keychain in memory; locked answers every read with ErrLocked's text.
type memSecrets struct {
	mu     sync.Mutex
	values map[string][]byte
	locked bool
}

func (m *memSecrets) Get(key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.locked {
		return nil, errors.New(Locked)
	}
	return m.values[key], nil
}

func (m *memSecrets) Set(key string, v []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.values == nil {
		m.values = map[string][]byte{}
	}
	m.values[key] = bytes.Clone(v)
	return nil
}

func (m *memSecrets) Add(key string, v []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.values[key]; ok {
		return errors.New(Exists)
	}
	if m.values == nil {
		m.values = map[string][]byte{}
	}
	m.values[key] = bytes.Clone(v)
	return nil
}

func (m *memSecrets) Remove(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.values, key)
	return nil
}

func (m *memSecrets) Keys() (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.locked {
		return "", errors.New(Locked)
	}
	return strings.Join(slices.Sorted(maps.Keys(m.values)), "\n"), nil
}

// memChip is the phone's security chip in memory: a value sealed by one chip opens with it alone;
// locked answers as the phone does before its first unlock.
type memChip struct {
	id     byte
	locked bool
}

func (c *memChip) Seal(plain []byte) ([]byte, error) {
	if c.locked {
		return nil, errors.New(Locked)
	}
	return append([]byte{c.id}, plain...), nil
}

func (c *memChip) Unseal(sealed []byte) ([]byte, error) {
	if c.locked {
		return nil, errors.New(Locked)
	}
	if len(sealed) == 0 || sealed[0] != c.id {
		return nil, errors.New("the chip answered -25293")
	}
	return sealed[1:], nil
}

func home(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ow")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir + "/home"
}

// roundTrip writes one line to the pipe and reads lines until one carries id.
func roundTrip(t *testing.T, p *Pipe, line string, id int) map[string]any {
	t.Helper()
	if err := p.Write([]byte(line + "\n")); err != nil {
		t.Fatal(err)
	}
	var buf []byte
	deadline := wait.Deadline()
	for time.Now().Before(deadline) {
		chunk, err := p.Read(1 << 16)
		if err != nil {
			t.Fatal(err)
		}
		buf = append(buf, chunk...)
		for {
			i := bytes.IndexByte(buf, '\n')
			if i < 0 {
				break
			}
			var m map[string]any
			if json.Unmarshal(buf[:i], &m) == nil {
				if n, ok := m["id"].(float64); ok && int(n) == id {
					return m
				}
			}
			buf = buf[i+1:]
		}
	}
	t.Fatalf("no answer to %d", id)
	return nil
}

// session opens the protocol on a pipe and answers the new session's id.
func session(t *testing.T, p *Pipe) string {
	t.Helper()
	roundTrip(t, p, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`, 1)
	n := roundTrip(t, p, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/","mcpServers":[]}}`, 2)
	return n["result"].(map[string]any)["sessionId"].(string)
}

// result runs a command in a session and answers the payload of its result event.
func result(t *testing.T, p *Pipe, session, command string) map[string]any {
	t.Helper()
	line := `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"` + session +
		`","prompt":[{"type":"text","text":"{\"command\":\"` + command + `\"}"}]}}` + "\n"
	if err := p.Write([]byte(line)); err != nil {
		t.Fatal(err)
	}
	var buf []byte
	for deadline := wait.Deadline(); time.Now().Before(deadline); {
		chunk, err := p.Read(1 << 16)
		if err != nil {
			t.Fatal(err)
		}
		buf = append(buf, chunk...)
		for i := bytes.IndexByte(buf, '\n'); i >= 0; i = bytes.IndexByte(buf, '\n') {
			var m struct {
				Params struct {
					Update struct {
						Content struct{ Text string } `json:"content"`
					} `json:"update"`
				} `json:"params"`
			}
			if json.Unmarshal(buf[:i], &m) == nil && m.Params.Update.Content.Text != "" {
				var event struct {
					Type    string         `json:"type"`
					Payload map[string]any `json:"payload"`
				}
				if json.Unmarshal([]byte(m.Params.Update.Content.Text), &event) == nil && event.Type == "result" {
					return event.Payload
				}
			}
			buf = buf[i+1:]
		}
	}
	t.Fatalf("%s did not answer", command)
	return nil
}

type recordedNotice struct {
	id, title, body, info string
	at                    int64
}

func (r *recordedNotice) Schedule(id string, at int64, title, body, info string) error {
	r.id, r.at, r.title, r.body, r.info = id, at, title, body, info
	return nil
}

func (r *recordedNotice) Withdraw(string) error { return nil }

// recordingBackups records the folders it is asked to keep out of backups, refusing them all
// when refuses is set.
type recordingBackups struct {
	refuses bool
	dirs    []string
}

func (b *recordingBackups) Exclude(dir string) error {
	b.dirs = append(b.dirs, dir)
	if b.refuses {
		return errors.New("the phone answered 513")
	}
	return nil
}

type phoneName string

func (p phoneName) Name() string { return string(p) }

// fakeBonjour is the phone's Bonjour: what it browses it reports to the sink, from another thread.
type fakeBonjour struct {
	mu          sync.Mutex
	advertised  []string
	stopped     []string
	browseStops int
	sink        NeighbourSink
}

func (f *fakeBonjour) Advertise(name string, port int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.advertised = append(f.advertised, name)
	return nil
}

func (f *fakeBonjour) StopAdvertising(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, name)
}

func (f *fakeBonjour) Browse(service string, sink NeighbourSink) error {
	f.mu.Lock()
	f.sink = sink
	f.mu.Unlock()
	go sink.Found("phone", "10.0.0.2", 7000)
	return nil
}

func (f *fakeBonjour) StopBrowsing(string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.browseStops++
}

// failingSecrets is a keychain whose every call fails with an error that is not Locked's.
type failingSecrets struct{}

func (failingSecrets) Get(string) ([]byte, error) {
	return nil, errors.New("errSecInteractionNotAllowed")
}

func (failingSecrets) Set(string, []byte) error { return errors.New("errSecDuplicateItem") }

func (failingSecrets) Add(string, []byte) error { return errors.New("errSecInteractionNotAllowed") }

func (failingSecrets) Remove(string) error { return errors.New("errSecItemNotFound") }

func (failingSecrets) Keys() (string, error) { return "", errors.New("errSecInteractionNotAllowed") }

type recordingNotifier struct {
	id, info  string
	at        int64
	withdrawn []string
}

func (r *recordingNotifier) Schedule(id string, at int64, _, _, info string) error {
	r.id, r.at, r.info = id, at, info
	return nil
}

func (r *recordingNotifier) Withdraw(id string) error {
	r.withdrawn = append(r.withdrawn, id)
	return nil
}

type fixedLocale string

func (l fixedLocale) Identifier() string { return string(l) }

type recordingBrowser struct{ opened []string }

func (b *recordingBrowser) Open(url string) error {
	b.opened = append(b.opened, url)
	return nil
}

// statusSecrets fails every call as the phone's keychain does, with the status it answered.
type statusSecrets struct{}

func (statusSecrets) Get(string) ([]byte, error) {
	return nil, errors.New("the keychain answered -25308")
}

func (statusSecrets) Set(string, []byte) error { return errors.New("the keychain answered -25308") }

func (statusSecrets) Add(string, []byte) error { return errors.New("the keychain answered -25308") }

func (statusSecrets) Remove(string) error { return errors.New("the keychain answered -25308") }

func (statusSecrets) Keys() (string, error) { return "", errors.New("the keychain answered -25308") }

// TestThePhonesEngine is what the phone app links, from start to the services it bridges: engines
// started from build values, a pipe that carries commands, a home one engine holds at a time, the
// refresh iOS ends, and the phone's services the engine sees as its own.
func TestThePhonesEngine(t *testing.T) {
	if !t.Run("an engine starts from its build values and answers as the build says", func(t *testing.T) {
		was := composition
		t.Cleanup(func() { SetComposition(was) })
		var docs []string
		SetComposition(func(b Build, p platform.Services) compose.Options {
			o := was(b, p)
			// As a composition that proves the app to the relay (the closed build's).
			o.RelayAuth = func(t http.RoundTripper) http.RoundTripper { return t }
			// The hook is wrapped by reflection: its type is the accounts service's, which the
			// mobile layer may not import (arch_test.go).
			hook := reflect.ValueOf(&o).Elem().FieldByName("AddressSources")
			sources := reflect.ValueOf(o.AddressSources)
			hook.Set(reflect.MakeFunc(hook.Type(), func(args []reflect.Value) []reflect.Value {
				docs = append(docs, args[0].Interface().(compose.Pieces).Accounts.ClientDocument)
				if sources.IsNil() {
					return []reflect.Value{reflect.Zero(hook.Type().Out(0))}
				}
				return sources.Call(args)
			}))
			return o
		})
		for _, c := range []struct {
			name, build, version, doc string
			push                      bool
		}{
			{"no build values", "", "", "", false},
			{"empty build values", `{}`, "", "", false},
			{"the build's relay, version and client document", `{"version":"1.2.3-abc1234","relay":"https://relay.example.org/v1","apns_environment":"development","oauth_client_document":"https://example.org/oauth/client"}`,
				"1.2.3-abc1234", "https://example.org/oauth/client", true},
			{"a relay that is not https", `{"relay":"http://relay.example.org/v1"}`, "", "", false},
			{"a relay with no host", `{"relay":"https://"}`, "", "", false},
		} {
			docs = nil
			e, err := Start(home(t), []byte(c.build), EmptyServices())
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			p, err := e.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			m := roundTrip(t, p, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`, 1)
			meta, _ := m["result"].(map[string]any)["_meta"].(map[string]any)
			agent, _ := m["result"].(map[string]any)["agentInfo"].(map[string]any)
			if meta["ow_plan"] != "open" {
				t.Errorf("%s: plan %v", c.name, meta["ow_plan"])
			}
			if c.version != "" && agent["version"] != c.version {
				t.Errorf("%s: the engine answers version %v, want the app's %s", c.name, agent["version"], c.version)
			}
			n := roundTrip(t, p, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/","mcpServers":[]}}`, 2)
			id := n["result"].(map[string]any)["sessionId"].(string)
			if got := result(t, p, id, "push.status")["offered"] == true; got != c.push {
				t.Errorf("%s: push offered %v, want %v", c.name, got, c.push)
			}
			p.Close()
			e.Close()
			if len(docs) != 1 || docs[0] != c.doc {
				t.Errorf("%s: the accounts service's client documents %q, want %q", c.name, docs, c.doc)
			}
		}

		if _, err := Start(home(t), []byte(`{not json`), EmptyServices()); err == nil {
			t.Fatal("bad build values started")
		}
		for _, raw := range []string{``, `{}`, `{"plan":"full","microsoft":"YES","relay":"https://relay.example.org/v1"}`,
			`{"plan":1}`, `[]`, `null`, `{"plan":"` + string(make([]byte, 1000)) + `"}`, `{`} {
			if b, err := readBuild([]byte(raw)); err != nil && b != (Build{}) {
				t.Fatalf("%q refused, and still values %+v", raw, b)
			}
		}

		// A build that names its plan starts only on the engine composed for it; one naming none starts on whichever.
		for _, open := range []func(string, []byte, *Services) (*Engine, error){Start, Open} {
			if e, err := open(home(t), []byte(`{"plan":"full"}`), EmptyServices()); err == nil || err.Error() != WrongPlan {
				if e != nil {
					e.Close()
				}
				t.Fatalf("a full build on the open engine: %v", err)
			}
			e, err := open(home(t), []byte(`{"plan":"open"}`), EmptyServices())
			if err != nil {
				t.Fatalf("an open build on the open engine: %v", err)
			}
			e.Close()
		}
	}) {
		return
	}

	if !t.Run("a pipe carries a command, a read is bounded, and a gone engine answers EOF", func(t *testing.T) {
		e, err := Start(home(t), []byte(`{}`), EmptyServices())
		if err != nil {
			t.Fatal(err)
		}
		p, err := e.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		id := session(t, p)
		end := roundTrip(t, p, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"`+id+
			`","prompt":[{"type":"text","text":"{\"command\":\"accounts.list\"}"}]}}`, 3)
		if end["error"] != nil {
			t.Fatalf("prompt %v", end)
		}

		// A read asks for at most what a read takes, whatever the app asks for.
		if err := p.Write([]byte(`{"jsonrpc":"2.0","id":9,"method":"initialize","params":{"protocolVersion":1}}` + "\n")); err != nil {
			t.Fatal(err)
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		got, err := p.Read(1 << 30)
		runtime.ReadMemStats(&after)
		if err != nil || len(got) == 0 {
			t.Fatalf("read %d: %v", len(got), err)
		}
		if grew := after.TotalAlloc - before.TotalAlloc; grew > 8<<20 {
			t.Fatalf("a read allocated %d octets", grew)
		}

		p.Close()
		done := make(chan error, 1)
		go func() {
			_, err := p.Read(0)
			done <- err
		}()
		if err := wait.Recv(t, "a read on a closed pipe", done); err == nil || err.Error() != EOF {
			t.Fatalf("read on a closed pipe: %v", err)
		}
		e.Close()

		// An engine the app holds none started in answers an error from every call, never a crash.
		for name, e := range map[string]*Engine{"nil": nil, "empty": {}} {
			if err := e.Suspend(10); err == nil {
				t.Errorf("%s: Suspend answered no error", name)
			}
			if err := e.Resume(); err == nil {
				t.Errorf("%s: Resume answered no error", name)
			}
			if _, err := e.RefreshAccount("a1", 0); err == nil {
				t.Errorf("%s: RefreshAccount answered no error", name)
			}
			if _, err := e.Pipe(); err == nil {
				t.Errorf("%s: Pipe answered no error", name)
			}
			e.Close()
		}
		var nilPipe *Pipe
		if _, err := nilPipe.Read(16); err == nil {
			t.Error("a nil pipe's Read answered no error")
		}
		if err := nilPipe.Write([]byte("x")); err == nil {
			t.Error("a nil pipe's Write answered no error")
		}
		nilPipe.Close()
	}) {
		return
	}

	if !t.Run("a home is held by one engine at a time, and a one-shot engine refreshes an account once", func(t *testing.T) {
		h := home(t)
		e, err := Start(h, nil, EmptyServices())
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		// The extension opening a home the app holds is told so by the error's text, to deliver unchanged.
		if _, err := Open(h, nil, EmptyServices()); err == nil || err.Error() != Running {
			t.Fatalf("opened a held home: %v", err)
		}
		if _, err := e.RefreshAccount("a1", wait.Deadline().UnixMilli()); err == nil {
			t.Fatal("a syncing engine refreshed an account on its own")
		}
		// A suspended engine whose home the extension took says so on Resume, so the app tries again.
		if err := e.Suspend(1000); err != nil {
			t.Fatal(err)
		}
		other, err := Open(h, nil, EmptyServices())
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Resume(); err == nil || err.Error() != Running {
			t.Fatalf("resumed on a held home: %v", err)
		}
		if _, err := Start(h, nil, EmptyServices()); err == nil {
			t.Fatal("a second engine started on a held home")
		}
		raw, err := other.RefreshAccount("a1", wait.Deadline().UnixMilli())
		other.Close()
		if err != nil {
			t.Fatalf("one-shot refresh: %v", err)
		}
		var r struct {
			NewMail    *int
			Failed     *bool
			Code       *string
			Incomplete *bool
		}
		if err := json.Unmarshal(raw, &r); err != nil || r.NewMail == nil || r.Failed == nil || r.Code == nil || r.Incomplete == nil {
			t.Fatalf("answer %s: %v", raw, err)
		}
		if err := e.Resume(); err != nil {
			t.Fatalf("resumed once the home was let go: %v", err)
		}
	}) {
		return
	}

	if !t.Run("iOS ending the background refresh interrupts the account under way at once", func(t *testing.T) {
		for _, millis := range []int64{math.MaxInt64, math.MaxInt64 / 1000, -5} {
			if d := graceOf(millis); d < 0 {
				t.Fatalf("a grace too long to count is the longest one, never negative: graceOf(%d) = %v", millis, d)
			}
		}
		if d := graceOf(1500); d != 1500*time.Millisecond {
			t.Fatalf("graceOf(1500) = %v", d)
		}

		srv := imapserver.Start(t, imapserver.Options{})
		h := home(t)
		a, key := composetest.SeedHome(t, h, srv, srv, imapserver.User)
		// The refresh's sign-in is held until the test ends: the refresh is under way, and only the
		// interrupt ends it.
		signingIn, held := make(chan struct{}, 1), make(chan struct{})
		t.Cleanup(func() { close(held) })
		srv.OnLogin(func() {
			select {
			case signingIn <- struct{}{}:
			default:
			}
			<-held
		})
		keys := &memSecrets{}
		if err := (secrets{keys}).Set(key, model.NewSecret(imapserver.Password)); err != nil {
			t.Fatal(err)
		}
		s := EmptyServices()
		s.Secrets = keys
		e, err := Open(h, nil, s)
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		done := make(chan struct{})
		go func() {
			_, _ = e.RefreshAccount(string(a.ID), time.Now().Add(time.Hour).UnixMilli())
			close(done)
		}()
		wait.Recv(t, "the refresh's sign-in", signingIn)
		e.Interrupt()
		wait.Recv(t, "the refresh to end after the interrupt", done)
	}) {
		return
	}

	if !t.Run("the keychain as the engine sees it keeps values, tells the lock from a miss, adds once and never carries the phone's text", func(t *testing.T) {
		var none *Services
		for name, s := range map[string]*Services{"nil": none, "empty": EmptyServices()} {
			p := s.platform()
			if p.Secrets != nil || p.Notify != nil || p.Locale != nil || p.Browser != nil || p.Neighbours != nil || p.Enclave != nil {
				t.Errorf("%s: a set given none gave services %+v", name, p)
			}
		}

		mem := &memSecrets{}
		p := (&Services{Secrets: mem}).platform()
		if err := p.Secrets.Set("imap/a1", model.NewSecret("hunter2")); err != nil {
			t.Fatal(err)
		}
		if got, ok, err := p.Secrets.Get("imap/a1"); err != nil || !ok || got.Reveal() != "hunter2" {
			t.Fatalf("read back %v %v", ok, err)
		}
		if err := p.Secrets.Remove("imap/a1"); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := p.Secrets.Get("imap/a1"); ok || err != nil {
			t.Fatalf("after removal: %v %v", ok, err)
		}
		if err := p.Secrets.Set("", model.NewSecret("x")); !errors.Is(err, platform.ErrSecretKey) || len(mem.values) != 0 {
			t.Fatalf("an empty key reached the phone: %v %v", err, mem.values)
		}

		// The keychain lists its keys; a key the list could not carry is refused.
		for _, k := range []string{"imap/a1", "refresh/a2", "sealed.datakey"} {
			if err := p.Secrets.Set(k, model.NewSecret("v")); err != nil {
				t.Fatal(err)
			}
		}
		lister, ok := p.Secrets.(platform.SecretLister)
		if !ok {
			t.Fatal("the phone's keychain cannot list")
		}
		if keys, err := lister.List(); err != nil || !slices.Equal(keys, []string{"imap/a1", "refresh/a2", "sealed.datakey"}) {
			t.Fatalf("listed %q %v", keys, err)
		}
		for _, k := range []string{"a\nb", "a\x00b"} {
			if err := p.Secrets.Set(k, model.NewSecret("x")); !errors.Is(err, platform.ErrSecretKey) {
				t.Fatalf("%q: %v", k, err)
			}
			if err := p.Secrets.(platform.SecretAdder).Add(k, model.NewSecret("x")); !errors.Is(err, platform.ErrSecretKey) {
				t.Fatalf("add %q: %v", k, err)
			}
		}
		forgetter, ok := p.Secrets.(platform.SecretsForgetter)
		if !ok {
			t.Fatal("the phone's keychain cannot be emptied")
		}
		if err := forgetter.RemoveAll(); err != nil || len(mem.values) != 0 {
			t.Fatalf("emptied: %v, %d left", err, len(mem.values))
		}
		if keys, err := lister.List(); err != nil || len(keys) != 0 {
			t.Fatalf("an empty keychain listed %q %v", keys, err)
		}
		mem.locked = true
		if _, err := lister.List(); !errors.Is(err, ErrLocked) {
			t.Fatalf("a locked list: %v", err)
		}
		mem.locked = false

		// The security chip seals and unseals through the bridge; a locked chip is locked.
		chip := &memChip{id: 7}
		sealing := (&Services{Secrets: mem, Enclave: chip}).platform()
		if sealing.Enclave == nil {
			t.Fatal("the phone's chip did not reach the engine")
		}
		sealed, err := sealing.Enclave.Seal([]byte("data key"))
		if err != nil || bytes.Equal(sealed, []byte("data key")) {
			t.Fatalf("sealed %q %v", sealed, err)
		}
		// The device's key crosses as it is, and its failures as the engine knows them.
		phoneKey := &fake.DeviceKey{}
		signing := (&Services{DeviceKey: phoneKey}).platform().DeviceKey
		public, err := signing.PublicKey()
		if signature, serr := signing.Sign([]byte("a request")); err != nil || serr != nil || len(public) != 65 || len(signature) != 64 {
			t.Errorf("device key: %d bytes %v, signature %d bytes %v", len(public), err, len(signature), serr)
		}
		phoneKey.Fail(errors.New(Locked))
		if _, err := signing.Sign(nil); !errors.Is(err, platform.ErrEnclaveLocked) {
			t.Errorf("locked: %v", err)
		}
		phoneKey.Fail(errors.New("the chip answered -25300"))
		var failed *KeychainError
		if _, err := signing.PublicKey(); !errors.As(err, &failed) || failed.Status != -25300 {
			t.Errorf("a key gone: %v", err)
		}
		if err := signing.Replace(); err != nil {
			t.Error(err)
		}
		if again, err := signing.PublicKey(); err != nil || string(again) == string(public) {
			t.Errorf("the key was not replaced: %v", err)
		}
		if plain, err := sealing.Enclave.Unseal(sealed); err != nil || string(plain) != "data key" {
			t.Fatalf("unsealed %q %v", plain, err)
		}
		if _, err := (&Services{Enclave: &memChip{id: 8}}).platform().Enclave.Unseal(sealed); err == nil {
			t.Fatal("another chip unsealed it")
		}
		chip.locked = true
		if _, err := sealing.Enclave.Unseal(sealed); !errors.Is(err, ErrLocked) || !errors.Is(err, platform.ErrEnclaveLocked) {
			t.Fatalf("a locked chip: %v", err)
		}

		// A locked keychain is not a missing secret; an add keeps the first value.
		locking := &memSecrets{}
		s := secrets{locking}
		if _, ok, err := s.Get("a"); ok || err != nil {
			t.Fatalf("missing: %v %v", ok, err)
		}
		locking.locked = true
		if _, ok, err := s.Get("a"); ok || !errors.Is(err, ErrLocked) {
			t.Fatalf("locked: %v %v", ok, err)
		}
		var adding platform.Secrets = secrets{&memSecrets{}}
		adder, ok := adding.(platform.SecretAdder)
		if !ok {
			t.Fatal("the phone's keychain cannot add")
		}
		if err := adder.Add("k", model.NewSecret("first")); err != nil {
			t.Fatal(err)
		}
		if err := adder.Add("k", model.NewSecret("second")); !errors.Is(err, platform.ErrSecretExists) {
			t.Fatalf("second add: %v", err)
		}
		if v, _, _ := adding.Get("k"); v.Reveal() != "first" {
			t.Fatalf("kept %q", v.Reveal())
		}

		// A failure that is not the lock is an error that is not ErrLocked, and never wraps the phone's error;
		// the OSStatus it answered is kept, only the number, never the phone's text (#283).
		broken := (&Services{Secrets: failingSecrets{}}).platform()
		_, ok, getErr := broken.Secrets.Get("k")
		if getErr == nil || ok || errors.Is(getErr, ErrLocked) {
			t.Fatalf("a failing read: %v %v", ok, getErr)
		}
		for name, err := range map[string]error{"get": getErr, "set": broken.Secrets.Set("k", model.NewSecret("v")), "remove": broken.Secrets.Remove("k")} {
			if err == nil {
				t.Errorf("a failing %s answered no error", name)
			}
			var inner interface{ Unwrap() error }
			if errors.As(err, &inner) {
				t.Errorf("%s wraps the phone's error: %v", name, err)
			}
		}
		status := (&Services{Secrets: statusSecrets{}}).platform()
		_, _, statusGet := status.Secrets.Get("k")
		for i, err := range []error{statusGet, status.Secrets.Set("k", model.NewSecret("v")),
			secrets{statusSecrets{}}.Add("k", model.NewSecret("v")), status.Secrets.Remove("k")} {
			var kc *KeychainError
			if !errors.As(err, &kc) || kc.Status != -25308 {
				t.Errorf("call %d: %v", i, err)
			}
		}
		var kc *KeychainError
		if !errors.As(getErr, &kc) || kc.Status != 0 {
			t.Errorf("an answer naming no status: %v", getErr)
		}
	}) {
		return
	}

	if !t.Run("the phone's notifications, sign-in sheet, locale, name and backups reach the engine as its own services", func(t *testing.T) {
		r := &recordingNotifier{}
		b := &recordingBrowser{}
		was := composition
		t.Cleanup(func() { SetComposition(was) })
		var given platform.Services
		SetComposition(func(_ Build, p platform.Services) compose.Options {
			given = p
			o := compose.Open(p)
			o.Plan = "full"
			return o
		})
		e, err := Open(home(t), []byte(`{"plan":"full"}`), &Services{Locale: fixedLocale("en-GB"), Device: phoneName("iPhone")})
		if err != nil {
			t.Fatalf("a full build on the full composition: %v", err)
		}
		e.Close()
		if given.Locale == nil || given.Locale.Locale() != "en-GB" || given.DeviceName() != "iPhone" {
			t.Fatal("the phone's services did not reach the composition")
		}

		// The engine keeps its home out of the phone's backups each time it opens it, and a
		// phone that can't keep it out still opens the mailbox.
		for _, refuses := range []bool{false, true} {
			backups := &recordingBackups{refuses: refuses}
			dir := home(t)
			e, err := Open(dir, []byte(`{"plan":"full"}`), &Services{Backups: backups})
			if err != nil {
				t.Fatalf("refusing %v: %v", refuses, err)
			}
			e.Close()
			if len(backups.dirs) != 1 || backups.dirs[0] != dir {
				t.Errorf("refusing %v: excluded %q, want the home %q", refuses, backups.dirs, dir)
			}
		}

		p := (&Services{Notifier: r, Browser: b, Locale: fixedLocale("sv-SE")}).platform()
		if got := p.Locale.Locale(); got != "sv-SE" {
			t.Errorf("locale %q", got)
		}
		at := time.Unix(1_800_000_000, 0)
		if err := p.Notify.Schedule("n1", at, "Title", "Body", nil); err != nil {
			t.Fatal(err)
		}
		if err := p.Notify.Withdraw("n1"); err != nil {
			t.Fatal(err)
		}
		if r.info != "{}" || r.at != at.Unix() || r.id != "n1" || !slices.Equal(r.withdrawn, []string{"n1"}) {
			t.Errorf("scheduled %q at %d as %q, withdrawn %v", r.id, r.at, r.info, r.withdrawn)
		}
		got := &recordedNotice{}
		if err := (notifier{got}).Schedule("r1", time.Unix(100, 0), "Lunch", "12:00", map[string]string{"event": "e3"}); err != nil {
			t.Fatal(err)
		}
		if got.id != "r1" || got.at != 100 || !strings.Contains(got.info, `"event":"e3"`) {
			t.Errorf("info did not travel as JSON: %+v", got)
		}

		ctx := context.Background()
		if err := p.Browser.Open(ctx, "https://login.example.org/authorize?x=1"); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"file:///etc/passwd", "javascript:alert(1)", "", "outwright://x"} {
			if err := p.Browser.Open(ctx, bad); !errors.Is(err, platform.ErrNotWebAddress) {
				t.Errorf("%q: %v", bad, err)
			}
		}
		if !slices.Equal(b.opened, []string{"https://login.example.org/authorize?x=1"}) {
			t.Errorf("opened %v", b.opened)
		}

	}) {
		return
	}

	t.Run("neighbours browse and advertise through the phone's Bonjour and stop with their context", func(t *testing.T) {
		f := &fakeBonjour{}
		n := neighbours{f}
		browseCtx, endBrowse := context.WithCancel(context.Background())
		ch, err := n.Browse(browseCtx, "_outwright-setup._tcp")
		if err != nil {
			t.Fatal(err)
		}
		if got := wait.Recv(t, "a find", ch); got.Name != "phone" || got.Host != "10.0.0.2" || got.Port != 7000 {
			t.Fatalf("got %+v", got)
		}
		endBrowse()
		wait.Returns(t, "the browse's channel to close", func() {
			for range ch {
			}
		})
		// A late find after the end is dropped, never a send on a closed channel.
		f.sink.Found("late", "10.0.0.3", 1)
		f.mu.Lock()
		stops := f.browseStops
		f.mu.Unlock()
		if stops != 1 {
			t.Fatalf("stopped %d times", stops)
		}

		adCtx, endAd := context.WithCancel(context.Background())
		if err := n.Advertise(adCtx, "Göran's iPhone", 7000); err != nil {
			t.Fatal(err)
		}
		endAd()
		wait.Until(t, "the advertising to stop", func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return len(f.stopped) == 1
		})
	})
}
