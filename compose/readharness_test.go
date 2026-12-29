// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"errors"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/davsync"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

// harness is the open registry on a copy of a store, composed as the daemon composes it, with
// nothing started: no sync, no queue sent, no upkeep, secrets in memory. Only the read commands
// are run on it; nothing reaches a server and nothing of the store copied from is changed.
type harness struct {
	db       *store.Store
	registry *commands.Registry
	// path is the copy the harness works on.
	path string
	// close stops what the harness composed and closes its store; once is enough, and the test's
	// end calls it too.
	close func()
}

// readHarness is a harness on a copy of the store at path, opened through SQLite's own driver.
func readHarness(t testing.TB, path string) *harness {
	t.Helper()
	return readHarnessDriver(t, path, "sqlite")
}

// readHarnessDriver is readHarness with the copy opened through driver (sqlite-recorded, say).
func readHarnessDriver(t testing.TB, path, driver string) *harness {
	t.Helper()
	return openHarness(t, copyStore(t, path), driver)
}

// readHarnessSealed is readHarnessDriver with the store's sealer given (nil for none, as the open
// build's).
func readHarnessSealed(t testing.TB, path, driver string, sealer store.Sealer) *harness {
	t.Helper()
	return openHarnessSealed(t, copyStore(t, path), driver, sealer)
}

// copyStore copies the store at path, with its log, into a directory of the test's.
func copyStore(t testing.TB, path string) string {
	t.Helper()
	copied := filepath.Join(t.TempDir(), "outwright.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := copyFile(path+suffix, copied+suffix); err != nil && !(suffix != "" && errors.Is(err, os.ErrNotExist)) {
			t.Fatalf("copying the store: %v", err)
		}
	}
	return copied
}

// openHarness is a harness on the store at path itself, which is a copy the test made: a fresh
// engine on it each time, as the timing's cold runs need. Its store has the sealer the shipped
// build has (testSealer), so what is measured is that build.
func openHarness(t testing.TB, path, driver string) *harness {
	t.Helper()
	return openHarnessSealed(t, path, driver, testSealer{})
}

// openHarnessSealed is openHarness with the store's sealer given (nil for none, as the open build's).
func openHarnessSealed(t testing.TB, path, driver string, sealer store.Sealer) *harness {
	t.Helper()
	db, err := store.OpenDriver(path, driver)
	if err != nil {
		t.Fatal(err)
	}
	if sealer != nil {
		db.SetSealer(sealer)
	}
	accts := &accounts.Service{Store: db, Secrets: &fake.Secrets{}, Providers: accounts.NewRegistry(accounts.Standard{})}
	locks := &accounts.Locks{}
	dav := davsync.New(davsync.Config{Store: db, Accounts: accts, Locks: locks, Notifier: &fake.Notifier{}})
	coordinator := mail.NewCoordinator(mail.CoordinatorConfig{Store: db, Accounts: accts, Locks: locks, Companion: dav,
		ActionDelay: time.Hour, PollInterval: time.Hour, ClockInterval: time.Hour, Protections: mail.NewProtections()})
	var once sync.Once
	h := &harness{db: db, path: path,
		registry: Registry(filepath.Join(t.TempDir(), "home"), "open", accts, coordinator, dav, nil, nil, nil),
		close: func() {
			once.Do(func() {
				coordinator.Stop()
				_ = dav.PauseReminders(context.Background())
				_ = db.Close()
			})
		}}
	t.Cleanup(h.close)
	return h
}

// copyFile copies a file; a large one on a Mac as a clone, which takes no time whatever its size.
func copyFile(from, to string) error {
	if info, err := os.Stat(from); err == nil && runtime.GOOS == "darwin" && info.Size() > 64<<20 {
		if exec.Command("cp", "-c", from, to).Run() == nil {
			return nil
		}
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// notStoreReads are the read commands that ask a server, start work or move files rather than
// read the store: the harness never runs them.
var notStoreReads = map[string]bool{
	"accounts.check": true, "accounts.discover": true, "accounts.provider": true, "accounts.software": true,
	"accounts.dav_lookup": true, "subscriptions.preview": true, "calendar.find": true, "mail.fetch_older": true,
	"sync.refresh": true, "sync.day_changed": true, "sync.metered": true, "sync.network_changed": true,
	"sync.reminders_again": true, "sync.zone_changed": true, "transfer.download": true, "transfer.upload": true,
	"diagnostics.export": true,
	// It lets go of rows a search brought in: it removes messages, which a read of the store never does.
	"mail.forget_found": true,
}

// readCommands are the registry's read commands the harness runs, by name.
func (h *harness) readCommands() []string {
	var out []string
	for _, c := range h.registry.Catalog("open").Commands {
		if c.Class != protocol.ClassRead || notStoreReads[c.Name] {
			continue
		}
		if _, ok := h.registry.Lookup(c.Name); ok {
			out = append(out, c.Name)
		}
	}
	slices.Sort(out)
	return out
}

// quietSink answers no question and drops every note.
type quietSink struct{}

func (quietSink) Progress(string) {}
func (quietSink) Ask(context.Context, protocol.Ask) (protocol.Answer, error) {
	return protocol.Answer{}, errors.New("the harness answers no question")
}

// run runs one command on the owner's connection, as the transport would after resolving it.
func (h *harness) run(ctx context.Context, name string, params map[string]string, cursor string) (commands.Result, error) {
	spec, resolved, err := h.registry.Resolve(name, params)
	if err != nil {
		return commands.Result{}, err
	}
	return spec.Run(ctx, commands.Request{Params: resolved, Cursor: cursor, Account: resolved["account"], Owner: true}, quietSink{})
}

// sampleIDs are ids of what the store holds, for the commands' id params: an account, its Inbox
// and another folder, messages of the Inbox, and the thread with the most of them.
type sampleIDs struct {
	account       model.AccountID
	inbox, folder model.FolderID
	messages      []model.MessageID
	// thread is a message of the thread with the most messages.
	thread     model.MessageID
	attachment model.MessageID
	// held is a message held with its body.
	held model.MessageID
	// attached is a message whose first attachment is a message (withAttachedMessage); none until
	// then.
	attached model.MessageID
}

// forwardedMessage is a message forwarding another as its first attachment.
var forwardedMessage = strings.Join([]string{"From: a@example.org", "To: owner@example.org", "Subject: Fwd: the meeting",
	"MIME-Version: 1.0", `Content-Type: multipart/mixed; boundary="f1"`, "",
	"--f1", "Content-Type: message/rfc822", `Content-Disposition: attachment; filename="meeting.eml"`, "",
	"From: b@example.org", "To: a@example.org", "Subject: The meeting", "", "The meeting of the budget.",
	"--f1--", ""}, "\r\n")

// withAttachedMessage makes a message of the Inbox other than the held one and the one with an
// attachment a forward of another message, its body held and its kept list none (as it is read
// from its body), for mail.attached.
func (h *harness) withAttachedMessage(t testing.TB, ids *sampleIDs) {
	t.Helper()
	ctx := context.Background()
	for _, id := range ids.messages {
		if id == ids.held || id == ids.attachment {
			continue
		}
		if err := h.db.SetBody(ctx, id, []byte(forwardedMessage), store.BodyFacts{Read: true}); err != nil {
			t.Fatal(err)
		}
		if err := h.db.SetAttachments(ctx, id, nil); err != nil {
			t.Fatal(err)
		}
		ids.attached = id
		return
	}
}

func (h *harness) ids(t testing.TB) sampleIDs {
	t.Helper()
	ctx := context.Background()
	list, err := h.db.Accounts(ctx)
	if err != nil || len(list) == 0 {
		t.Fatalf("no account in the store: %v", err)
	}
	// The account with an Archive whose Inbox holds the most mail, so archiving has somewhere to
	// go and every change has messages of its own; else the first account.
	var out sampleIDs
	out.account = list[0].ID
	var folders []model.Folder
	most := -1
	for i, a := range list {
		got, err := h.db.Folders(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			folders = got
		}
		if !slices.ContainsFunc(got, func(f model.Folder) bool { return f.Kind == model.FolderArchive }) {
			continue
		}
		held := 0
		for _, f := range got {
			if f.Kind == model.FolderInbox {
				index, err := h.db.FolderIndexRange(ctx, f.ID, 1, math.MaxUint32, math.MaxInt)
				if err != nil {
					t.Fatal(err)
				}
				held = len(index)
			}
		}
		if held > most {
			most, out.account, folders = held, a.ID, got
		}
	}
	for _, f := range folders {
		switch {
		case f.Kind == model.FolderInbox:
			out.inbox = f.ID
		case out.folder == 0 && f.Kind != model.FolderInbox:
			out.folder = f.ID
		}
	}
	index, err := h.db.FolderIndexRange(ctx, out.inbox, 1, math.MaxUint32, math.MaxInt)
	if err != nil {
		t.Fatal(err)
	}
	// The same messages every run, in id order: the first 200, and the first with an attachment
	// and a body however far it is.
	longest := 0
	for _, id := range slices.Sorted(maps.Values(index)) {
		if len(out.messages) >= 200 && out.attachment != 0 {
			break
		}
		m, err := h.db.Message(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if m.HasAttachment && m.HasBody && out.attachment == 0 {
			out.attachment = id
		}
		if len(out.messages) >= 200 {
			continue
		}
		out.messages = append(out.messages, id)
		if m.ThreadCount > longest {
			longest, out.thread = m.ThreadCount, id
		}
		if m.HasBody && out.held == 0 {
			out.held = id
		}
	}
	if len(out.messages) == 0 {
		t.Fatal("no message in the Inbox")
	}
	if out.held == 0 {
		out.held = out.messages[0]
	}
	if out.attachment == 0 {
		t.Fatal("no message in the Inbox with an attachment and a body")
	}
	return out
}

// words are what the searches are run with: a common word and a one-letter prefix; recipients by
// a part of an address or a name, and by a whole address.
var words = map[string][]string{
	"mail.search": {"meeting", "m", "to:a", "to:owner1", "to:owner2@example.org"}, "mail.suggest": {"m", "me"}, "mail.files": {""},
	"calendar.search": {"meeting"}, "contacts.search": {"ek"}, "setup.words": {"a"},
}

// calls are the params command name is run with: every combination of its choices, a folder or
// none, an account or none; the reason it cannot be run when one of its required params has
// nothing in the store to name.
func (h *harness) calls(name string, ids sampleIDs) ([]map[string]string, string) {
	spec, ok := h.registry.Lookup(name)
	if !ok {
		return nil, "not in the registry"
	}
	group, _, _ := strings.Cut(name, ".")
	combos := []map[string]string{{}}
	for _, p := range spec.Params {
		var options []string
		switch {
		case len(p.Choices) > 0:
			options = slices.Clone(p.Choices)
		case p.Kind == protocol.KindID && p.Name == "folder":
			options = []string{"", ids.inbox.Wire(), ids.folder.Wire()}
		case p.Kind == protocol.KindID && (p.Name == "account" || p.Of == protocol.OfAccount) && p.Required:
			options = []string{string(ids.account)}
		case p.Kind == protocol.KindID && (p.Name == "account" || p.Of == protocol.OfAccount):
			options = []string{"", string(ids.account)}
		case p.Kind == protocol.KindID && p.Name == "id" && group == "accounts":
			options = []string{string(ids.account)}
		case p.Kind == protocol.KindID && p.Name == "id" && name == "mail.attachment":
			options = []string{ids.attachment.Wire()}
		case p.Kind == protocol.KindID && p.Name == "id" && name == "mail.attached":
			if ids.attached != 0 {
				options = []string{ids.attached.Wire()}
			}
		case p.Kind == protocol.KindID && (p.Name == "id" && group == "mail" || p.Name == "message"):
			options = []string{ids.held.Wire()}
		case p.Kind == protocol.KindID && p.Name == "thread":
			options = []string{ids.thread.ThreadWire()}
		case p.Kind == protocol.KindIDs && p.Name == "ids":
			list := make([]string, 0, 50)
			for _, id := range ids.messages[:min(len(ids.messages), 50)] {
				list = append(list, id.Wire())
			}
			options = []string{strings.Join(list, ",")}
		case p.Kind == protocol.KindBool && (p.Name == "server" || p.Name == "fetch"):
			options = []string{protocol.BoolNo}
		case words[name] != nil && (p.Name == "query" || p.Name == "text" || p.Name == "prefix"):
			options = words[name]
		case p.Kind == protocol.KindInt && p.Required:
			options = []string{"0"}
		case !p.Required:
			options = []string{""}
		}
		if p.Required && (len(options) == 0 || slices.Contains(options, "")) {
			return nil, "nothing in the store for its " + p.Name
		}
		if !p.Required && p.Kind == protocol.KindID && !slices.Contains(options, "") {
			// An id that may be left out is run without it too (mail.read takes a message or a thread).
			options = append([]string{""}, options...)
		}
		if len(options) == 0 {
			options = []string{""}
		}
		var next []map[string]string
		for _, c := range combos {
			for _, v := range options {
				m := make(map[string]string, len(c)+1)
				for k, x := range c {
					m[k] = x
				}
				if v != "" {
					m[p.Name] = v
				}
				next = append(next, m)
			}
		}
		combos = next
	}
	return combos, ""
}
