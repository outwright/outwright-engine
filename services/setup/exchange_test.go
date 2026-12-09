// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/calendar"
)

// futurePart is a part only a later build has: it exports, and nothing reads it here.
type futurePart struct{}

func (futurePart) Name() string                                     { return "future" }
func (futurePart) Title() string                                    { return "Future things" }
func (futurePart) Version() int                                     { return 1 }
func (futurePart) Export(context.Context) ([]byte, error)           { return []byte(`{"keys":[1,2]}`), nil }
func (futurePart) Summary([]byte) ([]Item, error)                   { return nil, nil }
func (futurePart) Items(context.Context) []Item                     { return nil }
func (futurePart) Differences(context.Context, []byte) []Difference { return nil }
func (futurePart) Import(context.Context, []byte, int, Choices) Report {
	return Report{}
}

// brokenPart is a part this build reads, whose content it cannot read.
type brokenPart struct{ t *testing.T }

func (brokenPart) Name() string                                     { return "broken" }
func (brokenPart) Title() string                                    { return "Broken things" }
func (brokenPart) Version() int                                     { return 1 }
func (brokenPart) Export(context.Context) ([]byte, error)           { return []byte(`{}`), nil }
func (brokenPart) Summary([]byte) ([]Item, error)                   { return nil, adapter.ErrMalformed }
func (brokenPart) Items(context.Context) []Item                     { return nil }
func (brokenPart) Differences(context.Context, []byte) []Difference { return nil }
func (b brokenPart) Import(context.Context, []byte, int, Choices) Report {
	b.t.Error("an unreadable part is never imported")
	return Report{}
}

// renamedPart is another part's export under a name of its own.
type renamedPart struct {
	Part
	name string
}

func (r renamedPart) Name() string  { return r.name }
func (r renamedPart) Title() string { return r.name }

// recordingPart logs the order it is imported in.
type recordingPart struct {
	name string
	log  *orderLog
}

type orderLog struct {
	mu    sync.Mutex
	names []string
}

func (r recordingPart) Name() string                                   { return r.name }
func (r recordingPart) Title() string                                  { return r.name }
func (recordingPart) Version() int                                     { return 1 }
func (recordingPart) Export(context.Context) ([]byte, error)           { return []byte(`{}`), nil }
func (recordingPart) Summary([]byte) ([]Item, error)                   { return nil, nil }
func (recordingPart) Items(context.Context) []Item                     { return nil }
func (recordingPart) Differences(context.Context, []byte) []Difference { return nil }
func (r recordingPart) Import(context.Context, []byte, int, Choices) Report {
	r.log.mu.Lock()
	defer r.log.mu.Unlock()
	r.log.names = append(r.log.names, r.name)
	return Report{}
}

func passphrase(t testing.TB) adapter.Passphrase {
	t.Helper()
	p, err := adapter.GeneratePassphrase()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func makeFile(t testing.TB, e *Exchange, p adapter.Passphrase) []byte {
	t.Helper()
	file, _, err := e.Export(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

func previewFile(t testing.TB, e *Exchange, file []byte, p adapter.Passphrase) Preview {
	t.Helper()
	preview, err := e.PreviewFile(context.Background(), file, p)
	if err != nil {
		t.Fatal(err)
	}
	return preview
}

func restore(e *Exchange, p Preview, replacing []Difference, leavingOff ...string) Report {
	return e.Restore(context.Background(), p, replacing, leavingOff)
}

func partNames(p Preview) []string {
	out := []string{}
	for _, items := range p.Items {
		out = append(out, items.Name)
	}
	return out
}

func TestSubscriptionsMoveWithTheirAddresses(t *testing.T) {
	pass := passphrase(t)
	file := makeFile(t, sender(t).exchange(), pass)
	here := newDevice(t)

	r := restore(here.exchange(), previewFile(t, here.exchange(), file, pass), nil)

	if !slices.Contains(r.Added, calendarItem("Holidays")) {
		t.Errorf("report %+v", r)
	}
	held := subscriptionsOf(t, here)
	if len(held) != 1 || held[0].Calendar.Name != "Holidays" || held[0].Host != "cal.example.org" ||
		held[0].Calendar.Color != 0x2E9E6B {
		t.Fatalf("held %+v", held)
	}
	if v := secretOf(t, here.secrets, calendar.SubscriptionKey(held[0].Key)); v != holidaysAddress {
		t.Errorf("address %q", v)
	}
}

func TestACalendarAlreadyHereIsSkipped(t *testing.T) {
	pass := passphrase(t)
	d := sender(t)
	file := makeFile(t, d.exchange(), pass)

	r := restore(d.exchange(), previewFile(t, d.exchange(), file, pass), nil)

	if len(r.Added) != 0 || len(r.Skipped) == 0 {
		t.Errorf("report %+v", r)
	}
	for _, s := range r.Skipped {
		if s.Reason != AlreadyHere {
			t.Errorf("skip %+v", s)
		}
	}
	if n := len(subscriptionsOf(t, d)); n != 1 {
		t.Errorf("%d calendars", n)
	}
}

func TestAnUnknownPartIsListedNotMoved(t *testing.T) {
	pass := passphrase(t)
	file := makeFile(t, sender(t).exchange(futurePart{}), pass)
	here := newDevice(t)

	preview := previewFile(t, here.exchange(), file, pass)
	// Shown by the title its writer gave it.
	if !reflect.DeepEqual(preview.NotInThisBuild, []string{"Future things"}) ||
		!reflect.DeepEqual(partNames(preview), []string{"accounts", "subscriptions"}) {
		t.Errorf("preview %+v", preview)
	}
	r := restore(here.exchange(), preview, nil)
	if !reflect.DeepEqual(r.Skipped, []Skip{{Item: Item{Kind: ItemPart, Label: "Future things"}, Reason: NotInThisBuild}}) {
		t.Errorf("report %+v", r)
	}
	if got := emails(accountsOf(t, here.store)); !reflect.DeepEqual(got, []string{"pat@example.org"}) {
		t.Errorf("accounts %v", got)
	}
	if n := len(subscriptionsOf(t, here)); n != 1 {
		t.Errorf("%d calendars", n)
	}
}

// Files made before settings stopped coming along hold a settings part: it is passed over, never
// shown as left out.
func TestARetiredSettingsPartIsSkippedSilently(t *testing.T) {
	b := exportBundle(t, sender(t).exchange())
	b.Parts["settings"] = adapter.Part{Version: 1, Title: "Settings", Content: []byte(`{"values":{"focusedInbox":true}}`)}
	here := newDevice(t)

	preview := here.exchange().Preview(context.Background(), b)
	if len(preview.NotInThisBuild) != 0 || len(preview.Unreadable) != 0 {
		t.Errorf("preview %+v", preview)
	}
	r := restore(here.exchange(), preview, nil)
	for _, s := range r.Skipped {
		if s.Item.Kind == ItemPart {
			t.Errorf("skip %+v", s)
		}
	}
	if got := emails(accountsOf(t, here.store)); !reflect.DeepEqual(got, []string{"pat@example.org"}) {
		t.Errorf("accounts %v", got)
	}
}

func TestAnExportedBundleHoldsEveryPart(t *testing.T) {
	b, items, err := sender(t).exchange(futurePart{}).ExportBundle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for name := range b.Parts {
		names = append(names, name)
	}
	slices.Sort(names)
	if !reflect.DeepEqual(names, []string{"accounts", "future", "subscriptions"}) || b.Device != "Test phone" ||
		b.Parts["future"].Title != "Future things" || b.Version != adapter.BundleVersion {
		t.Errorf("bundle %+v", b)
	}
	if !slices.Contains(items, accountItem("pat@example.org")) || !slices.Contains(items, calendarItem("Holidays")) {
		t.Errorf("items %+v", items)
	}
}

func TestThePreviewOfABundleIsThePreviewOfItsFile(t *testing.T) {
	pass := passphrase(t)
	file := makeFile(t, sender(t).exchange(futurePart{}), pass)
	e := newDevice(t).exchange()

	b, err := adapter.ReadBundle(file, pass)
	if err != nil {
		t.Fatal(err)
	}
	if a, f := e.Preview(context.Background(), b), previewFile(t, e, file, pass); !reflect.DeepEqual(a, f) {
		t.Errorf("bundle %+v\nfile %+v", a, f)
	}
}

func TestACorruptFileRestoresNothing(t *testing.T) {
	pass := passphrase(t)
	file := makeFile(t, sender(t).exchange(), pass)
	here := newDevice(t)
	file[len(file)/2] ^= 0x01

	if _, err := here.exchange().PreviewFile(context.Background(), file, pass); err == nil {
		t.Error("a corrupt file opened")
	}
	if len(accountsOf(t, here.store)) != 0 || len(subscriptionsOf(t, here)) != 0 {
		t.Error("something was added")
	}
}

func TestAccountsAreRestoredFirst(t *testing.T) {
	log := &orderLog{}
	r := &Registry{}
	for _, name := range []string{"b", "accounts", "a"} {
		r.Register(recordingPart{name: name, log: log})
	}
	e := &Exchange{Parts: r, Device: "Test phone", Parameters: quick}
	pass := passphrase(t)

	_ = restore(e, previewFile(t, e, makeFile(t, e, pass), pass), nil)

	if !reflect.DeepEqual(log.names, []string{"accounts", "a", "b"}) {
		t.Errorf("order %v", log.names)
	}
}

// One part that cannot be read is listed as such; the others are restored.
func TestAPartThatCannotBeReadDoesNotStopTheOthers(t *testing.T) {
	pass := passphrase(t)
	file := makeFile(t, sender(t).exchange(renamedPart{Part: futurePart{}, name: "broken"}), pass)
	here := newDevice(t)
	e := here.exchange(brokenPart{t: t})

	preview := previewFile(t, e, file, pass)
	if !reflect.DeepEqual(preview.Unreadable, []string{"Broken things"}) ||
		!reflect.DeepEqual(partNames(preview), []string{"accounts", "subscriptions"}) {
		t.Errorf("preview %+v", preview)
	}
	r := restore(e, preview, nil)
	if !reflect.DeepEqual(r.Skipped, []Skip{{Item: Item{Kind: ItemPart, Label: "Broken things"}, Reason: Failed}}) {
		t.Errorf("report %+v", r)
	}
	if n := len(accountsOf(t, here.store)); n != 1 {
		t.Errorf("%d accounts", n)
	}
}

// A part with neither a title nor a name fit to show is listed with an empty title, for the
// screens to name.
func TestAPartWithNothingFitToShowIsListedWithoutATitle(t *testing.T) {
	pass := passphrase(t)
	file := makeFile(t, sender(t).exchange(renamedPart{Part: futurePart{}, name: "odd‮"}), pass)
	here := newDevice(t)

	preview := previewFile(t, here.exchange(), file, pass)
	if !reflect.DeepEqual(preview.NotInThisBuild, []string{""}) {
		t.Errorf("preview %+v", preview.NotInThisBuild)
	}
	r := restore(here.exchange(), preview, nil)
	if !reflect.DeepEqual(r.Skipped, []Skip{{Item: Item{Kind: ItemPart, Label: ""}, Reason: NotInThisBuild}}) {
		t.Errorf("report %+v", r)
	}
}

// A device restored from a backup: its store came back, its secret store did not. The file fills
// in the secrets and leaves the rest as the device has it.
func TestADeviceWithRowsButNoSecretsGetsTheSecretsFilledIn(t *testing.T) {
	pass := passphrase(t)
	original := sender(t)
	file := makeFile(t, original.exchange(), pass)
	restored := newDevice(t)
	for _, a := range accountsOf(t, original.store) {
		mustSave(t, restored.store, a)
	}
	for _, s := range subscriptionsOf(t, original) {
		addSubscription(t, restored, s.Key, "Renamed here", s.Calendar.Color, "")
	}

	r := restore(restored.exchange(), previewFile(t, restored.exchange(), file, pass), nil)

	if len(r.Added) != 0 || len(r.Restored) != 2 || !slices.Contains(r.Restored, accountItem("pat@example.org")) ||
		!slices.Contains(r.Restored, calendarItem("Holidays")) {
		t.Errorf("report %+v", r)
	}
	a := accountsOf(t, restored.store)[0]
	if v := secretOf(t, restored.secrets, accounts.PasswordKey(a.ID)); v != "hunter2" {
		t.Errorf("password %q", v)
	}
	s := subscriptionsOf(t, restored)[0]
	if v := secretOf(t, restored.secrets, calendar.SubscriptionKey(s.Key)); v != holidaysAddress || s.Calendar.Name != "Renamed here" {
		t.Errorf("address %q, name %q", v, s.Calendar.Name)
	}
}

// deviceWithAnotherPassword has the sender's account under its id, its password, name and
// signature changed since.
func deviceWithAnotherPassword(t testing.TB, original *device) *device {
	t.Helper()
	d := newDevice(t)
	for _, a := range accountsOf(t, original.store) {
		a.DisplayName = "Chosen here"
		a.Signature = "Signed here"
		mustSave(t, d.store, a)
		mustSet(t, d.secrets, accounts.PasswordKey(a.ID), "chosen here")
	}
	return d
}

func TestReplacingTakesOnlyTheSecret(t *testing.T) {
	pass := passphrase(t)
	original := sender(t)
	file := makeFile(t, original.exchange(), pass)
	d := deviceWithAnotherPassword(t, original)
	before := accountsOf(t, d.store)

	preview := previewFile(t, d.exchange(), file, pass)
	// The signature written here differs too, and is its own question.
	if got := ids(preview.Differences); !reflect.DeepEqual(got, []string{"password:pat@example.org", "signature:pat@example.org"}) {
		t.Fatalf("differences %v", got)
	}
	r := restore(d.exchange(), preview, preview.Differences[:1])

	if !reflect.DeepEqual(r.Replaced, []Item{accountItem("pat@example.org")}) || !r.ChangedAnything() {
		t.Errorf("report %+v", r)
	}
	if after := accountsOf(t, d.store); !reflect.DeepEqual(after, before) {
		t.Errorf("accounts changed: %+v", after)
	}
	if v := secretOf(t, d.secrets, accounts.PasswordKey(before[0].ID)); v != "hunter2" {
		t.Errorf("password %q", v)
	}
}

// The default: restoring without a choice leaves the device as it is.
func TestKeepingChangesNothing(t *testing.T) {
	pass := passphrase(t)
	original := sender(t)
	file := makeFile(t, original.exchange(), pass)
	d := deviceWithAnotherPassword(t, original)
	before := accountsOf(t, d.store)

	r := restore(d.exchange(), previewFile(t, d.exchange(), file, pass), nil)

	if len(r.Replaced) != 0 || !containsSkip(r, Skip{Item: accountItem("pat@example.org"), Reason: AlreadyHere}) {
		t.Errorf("report %+v", r)
	}
	if after := accountsOf(t, d.store); !reflect.DeepEqual(after, before) {
		t.Errorf("accounts changed")
	}
	if v := secretOf(t, d.secrets, accounts.PasswordKey(before[0].ID)); v != "chosen here" {
		t.Errorf("password %q", v)
	}
}

func TestAFileRestoredTwiceHasNoDifferences(t *testing.T) {
	pass := passphrase(t)
	file := makeFile(t, sender(t).exchange(), pass)
	d := newDevice(t)

	_ = restore(d.exchange(), previewFile(t, d.exchange(), file, pass), nil)

	if ds := previewFile(t, d.exchange(), file, pass).Differences; len(ds) != 0 {
		t.Errorf("differences %+v", ds)
	}
}

// An OAuth account's refresh token rotates on renewal between the two restores: still none.
func TestAFileRestoredTwiceHasNoDifferencesAfterARotatedToken(t *testing.T) {
	pass := passphrase(t)
	original := sender(t)
	oauth := setupAccount("olle@example.org", model.AuthOAuth, cloud)
	mustSave(t, original.store, oauth)
	mustSet(t, original.secrets, accounts.RefreshKey(oauth.ID), "refresh-1")
	file := makeFile(t, original.exchange(), pass)
	d := newDevice(t)

	_ = restore(d.exchange(), previewFile(t, d.exchange(), file, pass), nil)
	if v := secretOf(t, d.secrets, accounts.RefreshKey(oauth.ID)); v != "refresh-1" {
		t.Fatalf("token %q", v)
	}
	mustSet(t, d.secrets, accounts.RefreshKey(oauth.ID), "refresh-2")

	if ds := previewFile(t, d.exchange(), file, pass).Differences; len(ds) != 0 {
		t.Errorf("differences %+v", ds)
	}
}

// A setup is brought more than once: an answer kept is not asked again until either side
// changes, and an account left off stays off.

func TestASecondRunAsksNothing(t *testing.T) {
	original := sender(t)
	b := exportBundle(t, original.exchange())
	d := deviceWithAnotherPassword(t, original)
	ctx := context.Background()

	first := d.exchange().Preview(ctx, b)
	if len(first.Differences) != 2 {
		t.Fatalf("differences %+v", first.Differences)
	}
	_ = restore(d.exchange(), first, nil)

	again := d.exchange().Preview(ctx, b)
	if len(again.Differences) != 0 {
		t.Errorf("asked again: %v", ids(again.Differences))
	}
	if r := restore(d.exchange(), again, nil); len(r.Replaced) != 0 || r.ChangedAnything() {
		t.Errorf("report %+v", r)
	}
}

func TestAChangedOtherSideAsksAgain(t *testing.T) {
	original := sender(t)
	b := exportBundle(t, original.exchange())
	d := deviceWithAnotherPassword(t, original)
	ctx := context.Background()
	_ = restore(d.exchange(), d.exchange().Preview(ctx, b), nil)

	a := accountsOf(t, original.store)[0]
	mustSet(t, original.secrets, accounts.PasswordKey(a.ID), "changed there")
	changed := exportBundle(t, original.exchange())

	if got := ids(d.exchange().Preview(ctx, changed).Differences); !reflect.DeepEqual(got, []string{"password:pat@example.org"}) {
		t.Errorf("differences %v", got)
	}
}

func TestAReplacedAnswerIsNotRemembered(t *testing.T) {
	original := sender(t)
	b := exportBundle(t, original.exchange())
	d := deviceWithAnotherPassword(t, original)
	ctx := context.Background()
	first := d.exchange().Preview(ctx, b)
	_ = restore(d.exchange(), first, first.Differences[:1])

	a := accountsOf(t, d.store)[0]
	mustSet(t, d.secrets, accounts.PasswordKey(a.ID), "changed here")

	if got := ids(d.exchange().Preview(ctx, b).Differences); !reflect.DeepEqual(got, []string{"password:pat@example.org"}) {
		t.Errorf("differences %v", got)
	}
}

// The plan's: a kept answer is remembered only while both sides stay as they were; this
// device's side changing asks again too, and so does each kind of difference.
func TestAKeptAnswerIsAskedAgainWhenEitherSideChanges(t *testing.T) {
	original := sender(t)
	ctx := context.Background()
	b := exportBundle(t, original.exchange())
	d := deviceWithAnotherPassword(t, original)
	_ = restore(d.exchange(), d.exchange().Preview(ctx, b), nil)
	if ds := d.exchange().Preview(ctx, b).Differences; len(ds) != 0 {
		t.Fatalf("kept, still asked: %v", ids(ds))
	}

	// This side's password changes.
	a := accountsOf(t, d.store)[0]
	mustSet(t, d.secrets, accounts.PasswordKey(a.ID), "changed here")
	if got := ids(d.exchange().Preview(ctx, b).Differences); !reflect.DeepEqual(got, []string{"password:pat@example.org"}) {
		t.Errorf("after this side's password: %v", got)
	}
	_ = restore(d.exchange(), d.exchange().Preview(ctx, b), nil)

	// This side's signature changes.
	a.Signature = "Signed here, again"
	mustSave(t, d.store, a)
	if got := ids(d.exchange().Preview(ctx, b).Differences); !reflect.DeepEqual(got, []string{"signature:pat@example.org"}) {
		t.Errorf("after this side's signature: %v", got)
	}
	_ = restore(d.exchange(), d.exchange().Preview(ctx, b), nil)

	// The other side's servers change.
	there := accountsOf(t, original.store)[0]
	there.IMAP.Host = "imap.new.example.org"
	mustSave(t, original.store, there)
	changed := exportBundle(t, original.exchange())
	if got := ids(d.exchange().Preview(ctx, changed).Differences); !reflect.DeepEqual(got, []string{"servers:pat@example.org"}) {
		t.Errorf("after the other side's servers: %v", got)
	}
	_ = restore(d.exchange(), d.exchange().Preview(ctx, changed), nil)

	// Unchanged, never asked again.
	for range 2 {
		if ds := d.exchange().Preview(ctx, changed).Differences; len(ds) != 0 {
			t.Errorf("unchanged, asked: %v", ids(ds))
		}
	}
}

func TestALeftOffAccountIsNotAddedAndIsRemembered(t *testing.T) {
	original := sender(t)
	work := passwordAccount("work@example.org")
	mustSave(t, original.store, work)
	mustSet(t, original.secrets, accounts.PasswordKey(work.ID), "work")
	b := exportBundle(t, original.exchange())
	d := newDevice(t)
	ctx := context.Background()

	first := d.exchange().Preview(ctx, b)
	if len(first.LeftOff) != 0 {
		t.Errorf("left off %v", first.LeftOff)
	}
	r := restore(d.exchange(), first, nil, "work@example.org")
	if got := emails(accountsOf(t, d.store)); !reflect.DeepEqual(got, []string{"pat@example.org"}) {
		t.Errorf("accounts %v", got)
	}
	if !containsSkip(r, Skip{Item: accountItem("work@example.org"), Reason: LeftOff}) {
		t.Errorf("report %+v", r)
	}

	again := d.exchange().Preview(ctx, b)
	if !reflect.DeepEqual(again.LeftOff, []string{"work@example.org"}) {
		t.Errorf("left off %v", again.LeftOff)
	}
	_ = restore(d.exchange(), again, nil)
	got := emails(accountsOf(t, d.store))
	slices.Sort(got)
	if !reflect.DeepEqual(got, []string{"pat@example.org", "work@example.org"}) {
		t.Errorf("accounts %v", got)
	}
	if l := d.exchange().Preview(ctx, b).LeftOff; len(l) != 0 {
		t.Errorf("left off %v", l)
	}
}

// An account already here that the owner switches off is left as it is, whatever was chosen.
func TestALeftOffAccountHereIsLeftAlone(t *testing.T) {
	original := sender(t)
	b := exportBundle(t, original.exchange())
	d := deviceWithAnotherPassword(t, original)
	preview := d.exchange().Preview(context.Background(), b)

	r := restore(d.exchange(), preview, preview.Differences, "pat@example.org")

	a := accountsOf(t, d.store)[0]
	if v := secretOf(t, d.secrets, accounts.PasswordKey(a.ID)); v != "chosen here" || a.Signature != "Signed here" ||
		len(r.Replaced) != 0 {
		t.Errorf("password %q, signature %q, report %+v", v, a.Signature, r)
	}
}

// A difference of an account left off was never asked: switched on again, it is asked.
func TestAnUnaskedDifferenceIsNotRemembered(t *testing.T) {
	original := sender(t)
	b := exportBundle(t, original.exchange())
	d := deviceWithAnotherPassword(t, original)
	ctx := context.Background()
	_ = restore(d.exchange(), d.exchange().Preview(ctx, b), nil, "pat@example.org")

	if got := ids(d.exchange().Preview(ctx, b).Differences); !reflect.DeepEqual(got,
		[]string{"password:pat@example.org", "signature:pat@example.org"}) {
		t.Errorf("differences %v", got)
	}
}

// A memory that cannot be read is left as it is, never written over with nothing.
func TestAnUnreadableMemoryIsLeftAlone(t *testing.T) {
	original := sender(t)
	b := exportBundle(t, original.exchange())
	d := deviceWithAnotherPassword(t, original)
	mustSet(t, d.secrets, MemoryKey, "not json")

	_ = restore(d.exchange(), d.exchange().Preview(context.Background(), b), nil)

	if v := secretOf(t, d.secrets, MemoryKey); v != "not json" {
		t.Errorf("memory %q", v)
	}
}

// scripted answers each question in turn, and records them.
type scripted struct {
	mu        sync.Mutex
	asked     []Question
	useOther  map[string]bool
	leaveOff  []string
	failAfter int
	block     bool
}

func (s *scripted) Ask(ctx context.Context, q Question) (Answer, error) {
	s.mu.Lock()
	s.asked = append(s.asked, q)
	n := len(s.asked)
	block := s.block && n > s.failAfter
	s.mu.Unlock()
	if block {
		<-ctx.Done()
		return Answer{}, ctx.Err()
	}
	if q.Kind == QuestionList {
		return Answer{LeaveOff: s.leaveOff}, nil
	}
	return Answer{UseOther: s.useOther[q.ID]}, nil
}

// The run lists what comes with its switches, asks each difference one at a time with the spec's
// wording, and keeps each answer.
func TestARunAsksEachDifferenceAndKeepsEachAnswer(t *testing.T) {
	original := sender(t)
	b := exportBundle(t, original.exchange())
	d := deviceWithAnotherPassword(t, original)
	asker := &scripted{useOther: map[string]bool{"signature:pat@example.org": true}}

	r, err := d.exchange().Run(context.Background(), b, asker)
	if err != nil {
		t.Fatal(err)
	}

	if len(asker.asked) != 3 || asker.asked[0].Kind != QuestionList {
		t.Fatalf("asked %+v", asker.asked)
	}
	list := asker.asked[0]
	if !slices.Contains(list.Items, accountItem("pat@example.org")) || list.Title.English != "Import" || list.Title.Swedish != "Läs in" {
		t.Errorf("list %+v", list)
	}
	password, signature := asker.asked[1], asker.asked[2]
	if password.Kind != QuestionAccountSecret || password.Account != "pat@example.org" ||
		password.Text.English != "The password for pat@example.org is different in the file. Use it here?" ||
		password.Text.Swedish != "Lösenordet för pat@example.org är ett annat i filen. Vill du använda det på den här enheten?" ||
		password.Use.English != "Use it" || password.Keep.Swedish != "Behåll den här enhetens" ||
		password.Title.English != "Different on this device" {
		t.Errorf("password question %+v", password)
	}
	if signature.Kind != QuestionSignature || signature.Here != "Signed here" || signature.There != "-- \nOwner" {
		t.Errorf("signature question %+v", signature)
	}
	for _, q := range asker.asked {
		text := fmt.Sprintf("%+v", q)
		if strings.Contains(text, "hunter2") || strings.Contains(text, "chosen here") {
			t.Errorf("a secret in %s", text)
		}
	}
	a := accountsOf(t, d.store)[0]
	if v := secretOf(t, d.secrets, accounts.PasswordKey(a.ID)); v != "chosen here" || a.Signature != "-- \nOwner" {
		t.Errorf("password %q, signature %q", v, a.Signature)
	}
	if !reflect.DeepEqual(r.Replaced, []Item{accountItem("pat@example.org")}) {
		t.Errorf("report %+v", r)
	}

	// Kept, the password is not asked again; with nothing to choose, only the list is shown.
	again := &scripted{}
	if _, err := d.exchange().Run(context.Background(), b, again); err != nil {
		t.Fatal(err)
	}
	if len(again.asked) != 1 || again.asked[0].Kind != QuestionList {
		t.Errorf("asked again %+v", again.asked)
	}
}

// A move asks with the other device's words.
func TestAMoveAsksAboutTheOtherDevice(t *testing.T) {
	original := sender(t)
	b := exportBundle(t, original.exchange())
	d := deviceWithAnotherPassword(t, original)
	asker := &scripted{}

	if _, err := d.exchange().RunMove(context.Background(), b, asker); err != nil {
		t.Fatal(err)
	}
	if asker.asked[0].Title.English != "Bring here" || asker.asked[0].Title.Swedish != "Hämta hit" ||
		asker.asked[1].Text.English != "The password for pat@example.org is different on your other device. Use it here?" ||
		asker.asked[2].Text.Swedish != "Signaturen för pat@example.org skiljer sig på din andra enhet. Vill du använda den på den här enheten?" {
		t.Errorf("asked %+v", asker.asked)
	}
}

// An account switched off in the list is neither added nor asked about, and stays off.
func TestARunLeavesOffWhatTheListSwitchesOff(t *testing.T) {
	original := sender(t)
	b := exportBundle(t, original.exchange())
	d := deviceWithAnotherPassword(t, original)
	asker := &scripted{leaveOff: []string{"PAT@example.org"}, useOther: map[string]bool{"password:pat@example.org": true}}

	r, err := d.exchange().Run(context.Background(), b, asker)
	if err != nil {
		t.Fatal(err)
	}
	if len(asker.asked) != 1 || !containsSkip(r, Skip{Item: accountItem("pat@example.org"), Reason: LeftOff}) {
		t.Errorf("asked %+v, report %+v", asker.asked, r)
	}
	again := &scripted{leaveOff: []string{"pat@example.org"}}
	_, _ = d.exchange().Run(context.Background(), b, again)
	if !reflect.DeepEqual(again.asked[0].LeftOff, []string{"pat@example.org"}) {
		t.Errorf("list %+v", again.asked[0])
	}
}

// Two questions pending while the owner's app goes away: the run waits; its job cancelled, it
// ends with nothing added and nothing remembered.
func TestACancelledRunAddsNothing(t *testing.T) {
	original := sender(t)
	work := passwordAccount("work@example.org")
	mustSave(t, original.store, work)
	mustSet(t, original.secrets, accounts.PasswordKey(work.ID), "work")
	b := exportBundle(t, original.exchange())
	d := deviceWithAnotherPassword(t, original)
	before := accountsOf(t, d.store)
	ctx, cancel := context.WithCancel(context.Background())
	asker := &scripted{block: true, failAfter: 1}
	done := make(chan error, 1)
	go func() {
		_, err := d.exchange().Run(ctx, b, asker)
		done <- err
	}()
	for {
		asker.mu.Lock()
		n := len(asker.asked)
		asker.mu.Unlock()
		if n == 2 {
			break
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("run ended with %v", err)
	}
	if after := accountsOf(t, d.store); !reflect.DeepEqual(after, before) {
		t.Errorf("accounts %v", emails(after))
	}
	if len(subscriptionsOf(t, d)) != 0 {
		t.Error("a calendar was added")
	}
	if v := secretOf(t, d.secrets, MemoryKey); v != "" {
		t.Error("an answer was remembered")
	}
}

func TestARegistryKeepsTheFirstOfANameAndPutsAccountsFirst(t *testing.T) {
	log := &orderLog{}
	r := &Registry{}
	r.Register(recordingPart{name: "zeta", log: log})
	r.Register(recordingPart{name: "accounts", log: log})
	r.Register(futurePart{})
	r.Register(renamedPart{Part: futurePart{}, name: "future"})
	var names []string
	for _, p := range r.Parts() {
		names = append(names, p.Name())
	}
	if !reflect.DeepEqual(names, []string{"accounts", "future", "zeta"}) {
		t.Errorf("parts %v", names)
	}
	if _, ok := r.Parts()[1].(futurePart); !ok {
		t.Error("the second of a name replaced the first")
	}
}

// lateAsker answers every question, but its last one only after the run's job was cancelled.
type lateAsker struct {
	cancel context.CancelFunc
	asked  int
	last   int
}

func (l *lateAsker) Ask(_ context.Context, q Question) (Answer, error) {
	l.asked++
	if l.asked == l.last {
		l.cancel()
	}
	return Answer{UseOther: q.Kind != QuestionList}, nil
}

// A job cancelled while its last answer was on the way adds nothing, even when the answer comes.
func TestARunCancelledAtItsLastAnswerAddsNothing(t *testing.T) {
	original := sender(t)
	b := exportBundle(t, original.exchange())
	d := deviceWithAnotherPassword(t, original)
	before := accountsOf(t, d.store)
	ctx, cancel := context.WithCancel(context.Background())
	asker := &lateAsker{cancel: cancel, last: 3}

	if _, err := d.exchange().Run(ctx, b, asker); !errors.Is(err, context.Canceled) {
		t.Errorf("run ended with %v", err)
	}
	if after := accountsOf(t, d.store); !reflect.DeepEqual(after, before) || len(subscriptionsOf(t, d)) != 0 {
		t.Error("something was added")
	}
	if v := secretOf(t, d.secrets, accounts.PasswordKey(before[0].ID)); v != "chosen here" {
		t.Errorf("password %q", v)
	}
}

// A setup without accounts (only a subscribed calendar) still lists what comes, and asks before
// adding it.
func TestARunWithoutAccountsStillAsks(t *testing.T) {
	original := newDevice(t)
	addSubscription(t, original, "6f1d3c0e8b2a4d7e9a512c4b7e0f1a33", "Holidays", 0x2E9E6B, holidaysAddress)
	b := exportBundle(t, original.exchange())
	d := newDevice(t)
	asker := &scripted{}

	if _, err := d.exchange().Run(context.Background(), b, asker); err != nil {
		t.Fatal(err)
	}
	if len(asker.asked) != 1 || asker.asked[0].Kind != QuestionList || !slices.Contains(asker.asked[0].Items, calendarItem("Holidays")) {
		t.Errorf("asked %+v", asker.asked)
	}
}

// PreviewFile opens the file with pass and reads what each part holds, and how it differs from
// this device; nothing is added.
func (e *Exchange) PreviewFile(ctx context.Context, file []byte, pass adapter.Passphrase) (Preview, error) {
	b, err := adapter.ReadBundle(file, pass)
	if err != nil {
		return Preview{}, err
	}
	return e.Preview(ctx, b), nil
}
