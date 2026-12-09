// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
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

func TestStartWithEmptyBuildValues(t *testing.T) {
	e, err := Start(home(t), nil, EmptyServices())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p, err := e.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	m := roundTrip(t, p, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`, 1)
	result, _ := m["result"].(map[string]any)
	meta, _ := result["_meta"].(map[string]any)
	if meta["ow_plan"] != "open" {
		t.Fatalf("answer %v", m)
	}
}

func TestPipeRoundTripRunsACommand(t *testing.T) {
	e, err := Start(home(t), []byte(`{}`), EmptyServices())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p, _ := e.Pipe()
	defer p.Close()
	roundTrip(t, p, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`, 1)
	s := roundTrip(t, p, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/","mcpServers":[]}}`, 2)
	session := s["result"].(map[string]any)["sessionId"].(string)
	end := roundTrip(t, p, `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"`+session+
		`","prompt":[{"type":"text","text":"{\"command\":\"accounts.list\"}"}]}}`, 3)
	if end["error"] != nil {
		t.Fatalf("prompt %v", end)
	}
}

func TestOpenIsOneShot(t *testing.T) {
	h := home(t)
	e, err := Open(h, nil, EmptyServices())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Start(h, nil, EmptyServices()); err == nil {
		t.Fatal("a second engine started on a held home")
	}
	e.Close()
	again, err := Start(h, nil, EmptyServices())
	if err != nil {
		t.Fatalf("after Close: %v", err)
	}
	again.Close()
}

// A home another engine holds (the app's, while the extension opens one) is told apart by its
// error's text, so the extension delivers its notification unchanged instead of failing.
func TestAHeldHomeSaysRunning(t *testing.T) {
	h := home(t)
	e, err := Start(h, nil, EmptyServices())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if _, err := Open(h, nil, EmptyServices()); err == nil || err.Error() != Running {
		t.Fatalf("opened a held home: %v", err)
	}
}

type stubAttester struct{}

func (stubAttester) KeyID() (string, error)                { return "key", nil }
func (stubAttester) Attest(string, string) ([]byte, error) { return []byte("a"), nil }
func (stubAttester) Assert(string, string) ([]byte, error) { return []byte("a"), nil }
func (stubAttester) ForgetKey()                            {}

// pushOffered is push.status' offered on an engine started with build and an attester.
func pushOffered(t *testing.T, build string) bool {
	t.Helper()
	s := EmptyServices()
	s.Attester = stubAttester{}
	e, err := Open(home(t), []byte(build), s)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p, _ := e.Pipe()
	defer p.Close()
	roundTrip(t, p, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`, 1)
	n := roundTrip(t, p, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/","mcpServers":[]}}`, 2)
	session := n["result"].(map[string]any)["sessionId"].(string)
	line := `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"` + session +
		`","prompt":[{"type":"text","text":"{\"command\":\"push.status\"}"}]}}` + "\n"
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
					Type    string `json:"type"`
					Payload struct {
						Offered bool `json:"offered"`
					} `json:"payload"`
				}
				if json.Unmarshal([]byte(m.Params.Update.Content.Text), &event) == nil && event.Type == "result" {
					return event.Payload.Offered
				}
			}
			buf = buf[i+1:]
		}
	}
	t.Fatal("push.status did not answer")
	return false
}

// The build's relay is the engine's: push is offered with it (and the phone's attestation), and
// not with none or with one that is not https.
func TestTheBuildsRelayOffersPush(t *testing.T) {
	if !pushOffered(t, `{"relay":"https://relay.example.org/v1","apns_environment":"development"}`) {
		t.Fatal("not offered with the build's relay")
	}
	for _, build := range []string{`{}`, `{"relay":"http://relay.example.org/v1"}`, `{"relay":"https://"}`} {
		if pushOffered(t, build) {
			t.Errorf("offered with %s", build)
		}
	}
}

func TestBadBuildValuesAreRefused(t *testing.T) {
	if _, err := Start(home(t), []byte(`{not json`), EmptyServices()); err == nil {
		t.Fatal("bad build values started")
	}
}

func TestSecretsLockedIsNotMissing(t *testing.T) {
	m := &memSecrets{}
	s := secrets{m}
	if _, ok, err := s.Get("a"); ok || err != nil {
		t.Fatalf("missing: %v %v", ok, err)
	}
	_ = s.Set("a", model.NewSecret("pw"))
	if v, ok, err := s.Get("a"); !ok || err != nil || v.Reveal() != "pw" {
		t.Fatalf("kept: %v %v", ok, err)
	}
	m.locked = true
	if _, ok, err := s.Get("a"); ok || !errors.Is(err, ErrLocked) {
		t.Fatalf("locked: %v %v", ok, err)
	}
}

// The phone's keychain adds a secret only where there is none, and says so when there is one.
func TestSecretsAddKeepsTheFirst(t *testing.T) {
	var s platform.Secrets = secrets{&memSecrets{}}
	adder, ok := s.(platform.SecretAdder)
	if !ok {
		t.Fatal("the phone's keychain cannot add")
	}
	if err := adder.Add("k", model.NewSecret("first")); err != nil {
		t.Fatal(err)
	}
	if err := adder.Add("k", model.NewSecret("second")); !errors.Is(err, platform.ErrSecretExists) {
		t.Fatalf("second add: %v", err)
	}
	if v, _, _ := s.Get("k"); v.Reveal() != "first" {
		t.Fatalf("kept %q", v.Reveal())
	}
}

func TestNotifierInfoTravelsAsJSON(t *testing.T) {
	got := &recordedNotice{}
	n := notifier{got}
	if err := n.Schedule("r1", time.Unix(100, 0), "Lunch", "12:00", map[string]string{"event": "e3"}); err != nil {
		t.Fatal(err)
	}
	if got.id != "r1" || got.at != 100 || !strings.Contains(got.info, `"event":"e3"`) {
		t.Fatalf("%+v", got)
	}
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

// A suspended engine whose home another engine took meanwhile (the extension's one-shot) says so
// on Resume by the same text, so the app tries again rather than giving up on the engine.
func TestAResumeOnAHeldHomeSaysRunning(t *testing.T) {
	h := home(t)
	e, err := Start(h, nil, EmptyServices())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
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
	other.Close()
	if err := e.Resume(); err != nil {
		t.Fatalf("resumed once the home was let go: %v", err)
	}
}

// A build that names its plan starts only on the engine composed for it: the full app on the open
// engine (a framework bound without the full composition) refuses to start rather than run as the
// open build; a build naming none, as the open one does, starts on whichever it has.
func TestABuildStartsOnlyOnTheEngineOfItsPlan(t *testing.T) {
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
}

// The app's version, passed in the build values, is the version the engine answers with: the
// phone shows one version for the app and its engine.
func TestTheBuildsVersionIsTheEngines(t *testing.T) {
	e, err := Start(home(t), []byte(`{"version":"1.2.3-abc1234"}`), EmptyServices())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p, err := e.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	m := roundTrip(t, p, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`, 1)
	result, _ := m["result"].(map[string]any)
	agent, _ := result["agentInfo"].(map[string]any)
	if agent["version"] != "1.2.3-abc1234" {
		t.Fatalf("answer %v", m)
	}
}
