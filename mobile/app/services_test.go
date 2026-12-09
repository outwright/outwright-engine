// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
)

// failingSecrets is a keychain whose every call fails with an error that is not Locked's.
type failingSecrets struct{}

func (failingSecrets) Get(string) ([]byte, error) {
	return nil, errors.New("errSecInteractionNotAllowed")
}
func (failingSecrets) Set(string, []byte) error { return errors.New("errSecDuplicateItem") }
func (failingSecrets) Add(string, []byte) error { return errors.New("errSecInteractionNotAllowed") }
func (failingSecrets) Remove(string) error      { return errors.New("errSecItemNotFound") }

// A set left empty gives the engine none of the services; a nil set the same.
func TestAnEmptySetGivesNoServices(t *testing.T) {
	var none *Services
	for name, s := range map[string]*Services{"nil": none, "empty": EmptyServices()} {
		p := s.platform()
		if p.Secrets != nil || p.Notify != nil || p.Locale != nil || p.Browser != nil || p.Attest != nil || p.Neighbours != nil {
			t.Errorf("%s: services given %+v", name, p)
		}
	}
}

// The keychain as the engine sees it: a value kept is read back and removed, an empty value is
// none, an empty key is refused before the phone is asked, and a failure that is not the lock is
// an error that is not ErrLocked (the value may be missing, the engine is not told it is locked).
func TestTheKeychainAsTheEngineSeesIt(t *testing.T) {
	mem := &memSecrets{}
	p := (&Services{Secrets: mem}).platform()
	if err := p.Secrets.Set("imap/a1", model.NewSecret("hunter2")); err != nil {
		t.Fatal(err)
	}
	got, ok, err := p.Secrets.Get("imap/a1")
	if err != nil || !ok || got.Reveal() != "hunter2" {
		t.Fatalf("read back %v %v", ok, err)
	}
	if err := p.Secrets.Remove("imap/a1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := p.Secrets.Get("imap/a1"); ok || err != nil {
		t.Fatalf("after removal: %v %v", ok, err)
	}
	if err := p.Secrets.Set("", model.NewSecret("x")); !errors.Is(err, platform.ErrSecretKey) {
		t.Errorf("an empty key: %v", err)
	}
	if len(mem.values) != 0 {
		t.Errorf("an empty key reached the keychain: %v", mem.values)
	}

	broken := (&Services{Secrets: failingSecrets{}}).platform()
	if _, ok, err := broken.Secrets.Get("k"); err == nil || ok || errors.Is(err, ErrLocked) {
		t.Errorf("a failing read: %v %v", ok, err)
	}
	if err := broken.Secrets.Set("k", model.NewSecret("v")); err == nil {
		t.Error("a failing write answered no error")
	}
	if err := broken.Secrets.Remove("k"); err == nil {
		t.Error("a failing removal answered no error")
	}
}

// A keychain error never carries what the phone said: secrets' errors stay the engine's own.
func TestAKeychainErrorCarriesNotThePhonesText(t *testing.T) {
	p := (&Services{Secrets: failingSecrets{}}).platform()
	_, _, getErr := p.Secrets.Get("k")
	setErr := p.Secrets.Set("k", model.NewSecret("v"))
	removeErr := p.Secrets.Remove("k")
	for _, err := range []error{getErr, setErr, removeErr} {
		var inner interface{ Unwrap() error }
		if errors.As(err, &inner) {
			t.Errorf("wraps the phone's error: %v", err)
		}
	}
}

// Notifications without info travel as an empty JSON object; a withdrawal names the notice.
func TestANoticeWithoutInfoTravelsAsAnEmptyObject(t *testing.T) {
	r := &recordingNotifier{}
	p := (&Services{Notifier: r}).platform()
	at := time.Unix(1_800_000_000, 0)
	if err := p.Notify.Schedule("n1", at, "Title", "Body", nil); err != nil {
		t.Fatal(err)
	}
	if err := p.Notify.Withdraw("n1"); err != nil {
		t.Fatal(err)
	}
	if r.info != "{}" || r.at != at.Unix() || r.id != "n1" {
		t.Errorf("scheduled %q at %d as %q", r.id, r.at, r.info)
	}
	if !slices.Equal(r.withdrawn, []string{"n1"}) {
		t.Errorf("withdrawn %v", r.withdrawn)
	}
}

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

// The sign-in sheet opens only a web address: anything else is refused before the phone is asked.
func TestTheSignInSheetOpensOnlyAWebAddress(t *testing.T) {
	b := &recordingBrowser{}
	p := (&Services{Browser: b, Locale: fixedLocale("sv-SE")}).platform()
	if got := p.Locale.Locale(); got != "sv-SE" {
		t.Errorf("locale %q", got)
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
}

type recordingAttester struct {
	calls  []string
	forgot bool
}

func (a *recordingAttester) KeyID() (string, error) { return "key-1", nil }
func (a *recordingAttester) Attest(keyID, challenge string) ([]byte, error) {
	a.calls = append(a.calls, "attest "+keyID+" "+challenge)
	return []byte("attestation"), nil
}
func (a *recordingAttester) Assert(keyID, challenge string) ([]byte, error) {
	a.calls = append(a.calls, "assert "+keyID+" "+challenge)
	return []byte("assertion"), nil
}
func (a *recordingAttester) ForgetKey() { a.forgot = true }

// App Attest passes the key and challenge to the phone and its answers back unchanged.
func TestAppAttestPassesThrough(t *testing.T) {
	a := &recordingAttester{}
	p := (&Services{Attester: a}).platform()
	ctx := context.Background()
	key, err := p.Attest.KeyID(ctx)
	if err != nil || key != "key-1" {
		t.Fatalf("key %q %v", key, err)
	}
	if got, err := p.Attest.Attest(ctx, key, "c1"); err != nil || string(got) != "attestation" {
		t.Fatalf("attest %q %v", got, err)
	}
	if got, err := p.Attest.Assert(ctx, key, "c2"); err != nil || string(got) != "assertion" {
		t.Fatalf("assert %q %v", got, err)
	}
	p.Attest.ForgetKey(ctx)
	if !slices.Equal(a.calls, []string{"attest key-1 c1", "assert key-1 c2"}) || !a.forgot {
		t.Errorf("calls %v, forgot %v", a.calls, a.forgot)
	}
}

// The composition the full build's binding sets is the one the engine starts with: a build naming
// its plan starts on it, and the phone's services reach it.
func TestASetCompositionIsTheOneStarted(t *testing.T) {
	was := composition
	t.Cleanup(func() { SetComposition(was) })
	var given platform.Services
	SetComposition(func(_ Build, p platform.Services) compose.Options {
		given = p
		o := compose.Open(p)
		o.Plan = "full"
		return o
	})
	e, err := Open(home(t), []byte(`{"plan":"full"}`), &Services{Locale: fixedLocale("en-GB")})
	if err != nil {
		t.Fatalf("a full build on the full composition: %v", err)
	}
	e.Close()
	if given.Locale == nil || given.Locale.Locale() != "en-GB" {
		t.Errorf("the phone's services did not reach the composition")
	}
}

// A refresh of one account answers its result as JSON on the one-shot engine; on a syncing one it
// is refused, the sync being the engine's.
func TestRefreshAccountAnswersOnlyOnTheOneShotEngine(t *testing.T) {
	once, err := Open(home(t), nil, EmptyServices())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := once.RefreshAccount("a1", wait.Deadline().UnixMilli())
	once.Close()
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

	running, err := Start(home(t), nil, EmptyServices())
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close()
	if _, err := running.RefreshAccount("a1", wait.Deadline().UnixMilli()); err == nil {
		t.Error("a syncing engine refreshed an account on its own")
	}
}

// Once the engine is gone, a read answers EOF's text, never waits and never crashes.
func TestAReadAfterTheEngineEndsIsEOF(t *testing.T) {
	e, err := Start(home(t), nil, EmptyServices())
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	p.Close()
	done := make(chan error, 1)
	go func() {
		_, err := p.Read(0)
		done <- err
	}()
	if err := wait.Recv(t, "a read on a closed pipe", done); err == nil || err.Error() != EOF {
		t.Errorf("read on a closed pipe: %v", err)
	}
	e.Close()
}
