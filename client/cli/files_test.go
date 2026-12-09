// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

// attachmentDaemon answers mail.attachment with file, inline or as a download read in pieces,
// and transfer.upload by keeping what it is sent.
type attachmentDaemon struct {
	name     string
	file     []byte
	inline   bool
	uploaded [][]byte
}

func (d *attachmentDaemon) fake() *fakeConn {
	f := newFake()
	f.catalog.Commands = append(f.catalog.Commands,
		protocol.Command{Name: "mail.attachment", CLIPath: "mail attachment", Title: "Attachment", Group: "Mail",
			Class: protocol.ClassRead, Read: true, Available: true,
			Params: []protocol.Param{{Name: "id", Kind: protocol.KindString, Required: true}}},
		protocol.Command{Name: "mail.send", CLIPath: "mail send", Title: "Send", Group: "Mail", Class: protocol.ClassSend, Available: true,
			Params: []protocol.Param{{Name: "to", Kind: protocol.KindString, Required: true},
				{Name: "attachments", Kind: protocol.KindObjects, Fields: []protocol.Param{
					{Name: "name", Kind: protocol.KindString}, {Name: "type", Kind: protocol.KindString},
					{Name: "data", Kind: protocol.KindData}, {Name: "upload", Kind: protocol.KindUpload}}}}},
		protocol.Command{Name: "transfer.download", Title: "Download", Group: "Mail", Class: protocol.ClassRead, Read: true,
			Available: true, NotForAgents: true},
		protocol.Command{Name: "transfer.upload", Title: "Upload", Group: "Mail", Class: protocol.ClassRead, Read: true,
			Available: true, NotForAgents: true})
	var piece []byte
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		var payload any
		switch req.Command {
		case "mail.attachment":
			if d.inline {
				payload = map[string]any{"size": len(d.file), "name": d.name, "data": base64.StdEncoding.EncodeToString(d.file)}
			} else {
				payload = map[string]any{"size": len(d.file), "name": d.name, "download": "dl"}
			}
		case "transfer.download":
			offset, _ := strconv.Atoi(req.Params["offset"])
			end := min(offset+protocol.TransferChunk, len(d.file))
			payload = map[string]any{"data": base64.StdEncoding.EncodeToString(d.file[offset:end])}
		case "transfer.upload":
			b, _ := base64.StdEncoding.DecodeString(req.Params["data"])
			if req.Params["offset"] == "0" {
				piece = nil
			}
			piece = append(piece, b...)
			if size, _ := strconv.Atoi(req.Params["size"]); len(piece) == size {
				d.uploaded = append(d.uploaded, piece)
			}
			payload = map[string]any{"upload": "up-" + strconv.Itoa(len(d.uploaded))}
		default:
			payload = map[string]any{}
		}
		b, _ := json.Marshal(payload)
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Payload: b}
	}
	return f
}

// An attachment is written to --out, inline or read in pieces, readable by the owner alone.
func TestAnAttachmentIsWrittenToOut(t *testing.T) {
	for _, inline := range []bool{true, false} {
		file := bytes.Repeat([]byte("attachment bytes "), protocol.TransferChunk/8)
		d := &attachmentDaemon{file: file, inline: inline}
		f := d.fake()
		path := filepath.Join(t.TempDir(), "a.pdf")
		code, out, errOut := runCapturing(f, "", "--json", "mail", "attachment", "--id", "m1", "--out", path)
		if code != exitDone {
			t.Fatalf("inline %v: exit %d %s", inline, code, errOut)
		}
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, file) {
			t.Fatalf("inline %v: wrote %d octets: %v", inline, len(got), err)
		}
		if info, _ := os.Stat(path); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Errorf("mode %v", info.Mode())
		}
		var told struct {
			Out  string `json:"out"`
			Size int    `json:"size"`
		}
		if err := json.Unmarshal([]byte(out), &told); err != nil || told.Out != path || told.Size != len(file) {
			t.Errorf("inline %v: told %q", inline, out)
		}
		downloads := 0
		for _, req := range f.sent {
			if req.Command == "transfer.download" {
				downloads++
			}
		}
		if inline && downloads != 0 || !inline && downloads < 2 {
			t.Errorf("inline %v: %d downloads", inline, downloads)
		}
	}
}

// Without --out an attachment is saved under its own name in the current folder, its name kept
// to a name alone whatever the sender wrote; a file there already is kept unless --force.
func TestAnAttachmentWithoutOutIsSavedByItsName(t *testing.T) {
	for name, saved := range map[string]string{"invoice.pdf": "invoice.pdf", "../../etc/passwd": "passwd",
		"..": "attachment", "": "attachment", "a\\b\x1b[2Jc.txt": "b[2Jc.txt", ".hidden": "hidden"} {
		dir := t.TempDir()
		t.Chdir(dir)
		for _, inline := range []bool{true, false} {
			file := bytes.Repeat([]byte("x"), 3*protocol.TransferChunk)
			if inline {
				file = []byte("small")
			}
			d := &attachmentDaemon{file: file, inline: inline, name: name}
			if code, _, errOut := runCapturing(d.fake(), "", "mail", "attachment", "--id", "m1", "--force"); code != exitDone {
				t.Fatalf("%q: exit %d, %s", name, code, errOut)
			}
			got, err := os.ReadFile(filepath.Join(dir, saved))
			if err != nil || !bytes.Equal(got, file) {
				t.Errorf("%q (inline %v): %s holds %d bytes, %v", name, inline, saved, len(got), err)
			}
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 1 {
			t.Errorf("%q: %d files written", name, len(entries))
		}
	}
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("invoice.pdf", []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &attachmentDaemon{file: []byte("theirs"), inline: true, name: "invoice.pdf"}
	if code, _, _ := runCapturing(d.fake(), "", "mail", "attachment", "--id", "m1"); code == exitDone {
		t.Errorf("wrote over a file there")
	}
	if got, _ := os.ReadFile("invoice.pdf"); string(got) != "mine" {
		t.Errorf("the file there holds %q", got)
	}
}

// An attachment answer that does not read, or one the daemon says is larger than a file can be,
// writes nothing.
func TestABadAttachmentAnswerWritesNothing(t *testing.T) {
	for name, payload := range map[string]string{
		"unreadable": `"no"`,
		"too large":  `{"size":` + strconv.Itoa(protocol.TransferMaxFile+1) + `,"download":"dl"}`,
		"bad base64": `{"size":3,"data":"!!!"}`,
	} {
		f := (&attachmentDaemon{}).fake()
		f.answer = func(protocol.CommandRequest) protocol.Event {
			return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Payload: json.RawMessage(payload)}
		}
		path := filepath.Join(t.TempDir(), "a")
		if code, _, _ := runCapturing(f, "", "mail", "attachment", "--id", "m1", "--out", path); code != exitFailed {
			t.Errorf("%s: exit %d", name, code)
		}
		if _, err := os.Stat(path); err == nil {
			t.Errorf("%s: a file was written", name)
		}
	}
}

// A setup export whose size is none or over the largest is refused, and nothing is written.
func TestASetupExportOfABadSizeWritesNothing(t *testing.T) {
	for _, size := range []int{0, protocol.SetupMaxFile + 1} {
		f := withExport(nil)
		f.answer = func(protocol.CommandRequest) protocol.Event {
			return protocol.Event{Type: protocol.TypeResult, JobID: "j1",
				Payload: json.RawMessage(`{"download":"dl","size":` + strconv.Itoa(size) + `}`)}
		}
		path := filepath.Join(t.TempDir(), "s")
		if code, _, _ := runCapturing(f, "\n", "setup", "export", "--out", path); code != exitFailed {
			t.Errorf("size %d: exit %d", size, code)
		}
		if _, err := os.Stat(path); err == nil {
			t.Errorf("size %d: a file was written", size)
		}
	}
}

// Files together over what a command takes inline go up in pieces first, each object then naming
// its upload instead of carrying its bytes; under it they go inline.
func TestLargeFilesGoUpBeforeTheCommand(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.pdf")
	bigData := bytes.Repeat([]byte("p"), protocol.InlineMax/2+10)
	small := filepath.Join(dir, "small.txt")
	if os.WriteFile(big, bigData, 0o600) != nil || os.WriteFile(small, []byte("hello"), 0o600) != nil {
		t.Fatal("write")
	}
	d := &attachmentDaemon{}
	f := d.fake()
	code, _, errOut := runCapturing(f, "", "mail", "send", "--to", "a@example.org", "--attachments", big, "--attachments", big, "--attachments", small)
	if code != exitDone {
		t.Fatalf("exit %d %s", code, errOut)
	}
	last := f.sent[len(f.sent)-1]
	var list []map[string]string
	if last.Command != "mail.send" || json.Unmarshal([]byte(last.Params["attachments"]), &list) != nil || len(list) != 3 {
		t.Fatalf("sent %+v", last)
	}
	for i, obj := range list {
		if obj["data"] != "" || obj["upload"] == "" {
			t.Errorf("%d: %v", i, obj)
		}
	}
	if list[0]["name"] != "big.pdf" || list[2]["name"] != "small.txt" {
		t.Errorf("names %v", list)
	}
	if len(d.uploaded) != 3 || !bytes.Equal(d.uploaded[0], bigData) || string(d.uploaded[2]) != "hello" {
		t.Errorf("uploaded %d files", len(d.uploaded))
	}

	under := (&attachmentDaemon{}).fake()
	if code, _, _ := runCapturing(under, "", "mail", "send", "--to", "a@example.org", "--attachments", small); code != exitDone {
		t.Fatalf("exit %d", code)
	}
	if len(under.sent) != 1 {
		t.Fatalf("sent %d", len(under.sent))
	}
	var inline []map[string]string
	if json.Unmarshal([]byte(under.sent[0].Params["attachments"]), &inline) != nil || len(inline) != 1 ||
		inline[0]["data"] != base64.StdEncoding.EncodeToString([]byte("hello")) || inline[0]["upload"] != "" {
		t.Errorf("inline %+v", under.sent[0].Params)
	}
}

// An upload the daemon refuses fails the command before it is sent.
func TestARefusedUploadFailsTheCommand(t *testing.T) {
	big := filepath.Join(t.TempDir(), "big.bin")
	if os.WriteFile(big, make([]byte, protocol.InlineMax+1), 0o600) != nil {
		t.Fatal("write")
	}
	f := (&attachmentDaemon{}).fake()
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeError, JobID: "j1", Code: "too_large"}
	}
	if code, _, _ := runCapturing(f, "", "mail", "send", "--to", "a@example.org", "--attachments", big); code != exitFailed {
		t.Errorf("exit %d", code)
	}
	for _, req := range f.sent {
		if req.Command == "mail.send" {
			t.Error("the command was sent")
		}
	}
}

// daemon status only asks a running daemon: one not running, or one that can't be reached, fails
// and none is started; a stop or restart once the jobs are done dials nothing.
func TestDaemonStatusAndStopWhenDone(t *testing.T) {
	for name, dialErr := range map[string]error{"running": nil, "not running": syscall.ENOENT, "refused": syscall.ECONNREFUSED, "other": errors.New("x")} {
		var modes []dialMode
		e := env{
			dial: func(_ context.Context, m dialMode) (Conn, error) {
				modes = append(modes, m)
				if dialErr != nil {
					return nil, dialErr
				}
				return newFake(), nil
			},
			stop: func(bool, bool) error { t.Error("status stopped the daemon"); return nil },
		}
		var out, errOut bytes.Buffer
		code := e.main([]string{"daemon", "status"}, strings.NewReader(""), &out, &errOut)
		want := exitDone
		if dialErr != nil {
			want = exitFailed
		}
		if code != want || len(modes) != 1 || modes[0] != dialStatus {
			t.Errorf("%s: exit %d, dialed %v", name, code, modes)
		}
	}
	for _, what := range []string{"stop", "restart"} {
		code, stops, modes := runDaemon(t, nil, what, "--when-done")
		if code != exitDone || len(stops) != 1 || !stops[0].whenDone || len(modes) != 0 {
			t.Errorf("%s --when-done: exit %d, stops %v, dialed %v", what, code, stops, modes)
		}
	}
	if code, _, _ := runDaemon(t, errors.New("gone"), "stop"); code != exitFailed {
		t.Errorf("a failed stop: exit %d", code)
	}
}

// The diagnostics report is saved to a file, under --out or a dated name of its own, never
// printed.
func TestTheDiagnosticsReportIsSaved(t *testing.T) {
	report := []byte("accounts 1\nsync ok\n")
	f := newFake()
	f.catalog.Commands = append(f.catalog.Commands, protocol.Command{Name: "diagnostics.export", CLIPath: "diagnostics export",
		Class: protocol.ClassRead, Read: true, Available: true, CLIFile: &protocol.CLIFile{Field: "archive", Name: "outwright-diagnostics.txt"}})
	f.answer = func(protocol.CommandRequest) protocol.Event {
		b, _ := json.Marshal(map[string]string{"archive": base64.StdEncoding.EncodeToString(report)})
		return protocol.Event{Type: protocol.TypeResult, Answer: "Diagnostics.", Payload: b}
	}
	dir := t.TempDir()
	t.Chdir(dir)
	code, out, errOut := runCapturing(f, "", "diagnostics", "export")
	if code != exitDone || strings.Contains(out, base64.StdEncoding.EncodeToString(report)) {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "outwright-diagnostics-") || !strings.HasSuffix(entries[0].Name(), ".txt") {
		t.Fatalf("wrote %v", entries)
	}
	if got, _ := os.ReadFile(entries[0].Name()); !bytes.Equal(got, report) {
		t.Errorf("the file holds %q", got)
	}
	path := filepath.Join(dir, "report.txt")
	if code, _, _ := runCapturing(f, "", "diagnostics", "export", "--out", path); code != exitDone {
		t.Fatalf("--out: exit %d", code)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, report) {
		t.Errorf("--out holds %q", got)
	}
}

// Any command whose catalog entry names the field holding a file is saved the same way: the
// field's bytes, never printed, and a file there kept unless --force.
func TestAFileTheCatalogNamesIsSaved(t *testing.T) {
	key := []byte("-----BEGIN PGP PRIVATE KEY BLOCK-----\n")
	f := newFake()
	f.catalog.Commands = append(f.catalog.Commands, protocol.Command{Name: "keys.export", CLIPath: "keys export",
		Class: protocol.ClassRead, Available: true, CLIFile: &protocol.CLIFile{Field: "data", Name: "key.asc"}})
	f.answer = func(protocol.CommandRequest) protocol.Event {
		b, _ := json.Marshal(map[string]string{"account": "a1", "data": base64.StdEncoding.EncodeToString(key)})
		return protocol.Event{Type: protocol.TypeResult, Payload: b}
	}
	dir := t.TempDir()
	t.Chdir(dir)
	path := filepath.Join(dir, "mine.asc")
	if code, out, _ := runCapturing(f, "", "keys", "export", "--out", path); code != exitDone || strings.Contains(out, "PGP") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, key) {
		t.Errorf("the file holds %q", got)
	}
	if code, _, _ := runCapturing(f, "", "keys", "export", "--out", path); code == exitDone {
		t.Errorf("wrote over a file there")
	}
	if code, _, _ := runCapturing(f, "", "keys", "export"); code != exitDone {
		t.Fatalf("no --out: exit %d", code)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("files %v", entries)
	}
}

// Without --out setup export saves under a dated name of its own, as every command that saves a
// file does.
func TestSetupExportSavesUnderItsOwnName(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if code, _, errOut := runCapturing(withExport([]byte("sealed")), "\n", "setup", "export"); code != exitDone {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "outwright-setup-") || !strings.HasSuffix(entries[0].Name(), ".outwright-setup") {
		t.Fatalf("wrote %v", entries)
	}
}

// --out - writes the file's bytes to standard output and no file, what is said beside them going
// to standard error; the passphrase of a setup too.
func TestOutDashIsStandardOutput(t *testing.T) {
	report := []byte("accounts 1\n")
	f := newFake()
	f.catalog.Commands = append(f.catalog.Commands, protocol.Command{Name: "diagnostics.export", CLIPath: "diagnostics export",
		Class: protocol.ClassRead, Read: true, Available: true, CLIFile: &protocol.CLIFile{Field: "archive", Name: "outwright-diagnostics.txt"}})
	f.answer = func(protocol.CommandRequest) protocol.Event {
		b, _ := json.Marshal(map[string]string{"archive": base64.StdEncoding.EncodeToString(report)})
		return protocol.Event{Type: protocol.TypeResult, Answer: "Diagnostics.", Payload: b}
	}
	dir := t.TempDir()
	t.Chdir(dir)
	code, out, _ := runCapturing(f, "", "diagnostics", "export", "--out", "-")
	if entries, _ := os.ReadDir(dir); code != exitDone || out != string(report) || len(entries) != 0 {
		t.Errorf("exit %d, stdout %q, files %v", code, out, entries)
	}
	code, out, errOut := runCapturing(withExport([]byte("sealed")), "\n", "setup", "export", "--out", "-")
	if entries, _ := os.ReadDir(dir); code != exitDone || out != "sealed" || !strings.Contains(errOut, "abacus") || len(entries) != 0 {
		t.Errorf("setup: exit %d, stdout %q, stderr %q, files %v", code, out, errOut, entries)
	}
}
