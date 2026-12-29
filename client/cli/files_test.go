// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

// fileCommand adds to f a command whose catalog entry names the field holding its file, answering
// with that field set to the bytes.
func fileCommand(f *fakeConn, name, path, field, saved string, bytes []byte) {
	f.catalog.Commands = append(f.catalog.Commands, protocol.Command{Name: name, CLIPath: path,
		Class: protocol.ClassRead, Read: true, Available: true, CLIFile: &protocol.CLIFile{Field: field, Name: saved}})
	f.answer = func(protocol.CommandRequest) protocol.Event {
		b, _ := json.Marshal(map[string]string{field: base64.StdEncoding.EncodeToString(bytes)})
		return protocol.Event{Type: protocol.TypeResult, Answer: "Saved.", Payload: b}
	}
}

// TestTheCommandLineMovesFiles is files going down to the disk and up to the daemon: an
// attachment, a report, a setup file, and what a message carries.
func TestTheCommandLineMovesFiles(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	chunk := protocol.TransferChunk

	if !t.Run("an attachment is written to --out, inline or read in pieces, readable by the owner alone", func(t *testing.T) {
		for _, inline := range []bool{true, false} {
			file := bytes.Repeat([]byte("attachment bytes "), chunk/8)
			d := &attachmentDaemon{file: file, inline: inline}
			f := d.fake()
			path := filepath.Join(dir, "a.pdf")
			code, out, errOut := runCapturing(f, "", "--json", "mail", "attachment", "--id", "m1", "--out", path)
			if got, err := os.ReadFile(path); code != exitDone || err != nil || !bytes.Equal(got, file) {
				t.Fatalf("inline %v: exit %d %s, wrote %d octets: %v", inline, code, errOut, len(got), err)
			}
			if info, _ := os.Stat(path); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
				t.Errorf("mode %v", info.Mode())
			}
			var told struct {
				Out  string `json:"out"`
				Size int    `json:"size"`
			}
			if json.Unmarshal([]byte(out), &told) != nil || told.Out != path || told.Size != len(file) {
				t.Errorf("told %q", out)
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
			_ = os.Remove(path)
		}
	}) {
		return
	}

	if !t.Run("without --out a file is saved under a safe name of its own and never over one that is there", func(t *testing.T) {
		for name, saved := range map[string]string{"invoice.pdf": "invoice.pdf", "../../etc/passwd": "passwd", "..": "attachment",
			"": "attachment", "a\\b\x1b[2Jc.txt": "b[2Jc.txt", ".hidden": "hidden"} {
			d := &attachmentDaemon{file: []byte("small"), inline: true, name: name}
			if code, _, errOut := runCapturing(d.fake(), "", "mail", "attachment", "--id", "m1", "--force"); code != exitDone {
				t.Fatalf("%q: exit %d, %s", name, code, errOut)
			}
			if got, err := os.ReadFile(filepath.Join(dir, saved)); err != nil || string(got) != "small" {
				t.Errorf("%q: %s holds %q, %v", name, saved, got, err)
			}
		}
		before, _ := os.ReadDir(dir)
		d := &attachmentDaemon{file: []byte("theirs"), inline: true, name: "invoice.pdf"}
		if code, _, _ := runCapturing(d.fake(), "", "mail", "attachment", "--id", "m1"); code == exitDone {
			t.Error("wrote over a file there")
		}
		if got, _ := os.ReadFile("invoice.pdf"); string(got) != "small" {
			t.Errorf("the file there holds %q", got)
		}
		if after, _ := os.ReadDir(dir); len(after) != len(before) {
			t.Errorf("files %d, then %d", len(before), len(after))
		}
	}) {
		return
	}

	if !t.Run("a bad answer or a size no file can have writes nothing", func(t *testing.T) {
		for name, payload := range map[string]string{
			"unreadable": `"no"`, "too large": `{"size":` + strconv.Itoa(protocol.TransferMaxFile+1) + `,"download":"dl"}`, "bad base64": `{"size":3,"data":"!!!"}`,
		} {
			f := (&attachmentDaemon{}).fake()
			f.answer = func(protocol.CommandRequest) protocol.Event {
				return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Payload: json.RawMessage(payload)}
			}
			path := filepath.Join(dir, "bad-"+strings.ReplaceAll(name, " ", "-"))
			if code, _, _ := runCapturing(f, "", "mail", "attachment", "--id", "m1", "--out", path); code != exitFailed {
				t.Errorf("%s: exit %d", name, code)
			}
			if _, err := os.Stat(path); err == nil {
				t.Errorf("%s: a file was written", name)
			}
		}
		for _, size := range []int{0, protocol.SetupMaxFile + 1} {
			f := withExport(nil)
			f.answer = func(protocol.CommandRequest) protocol.Event {
				return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Payload: json.RawMessage(`{"download":"dl","size":` + strconv.Itoa(size) + `}`)}
			}
			path := filepath.Join(dir, "badsetup")
			if code, _, _ := runCapturing(f, "\n", "setup", "export", "--out", path); code != exitFailed {
				t.Errorf("setup size %d: exit %d", size, code)
			}
			if _, err := os.Stat(path); err == nil {
				t.Errorf("setup size %d: a file was written", size)
			}
		}
	}) {
		return
	}

	if !t.Run("files over what a command takes inline go up in pieces first, and a refused upload fails the command", func(t *testing.T) {
		big, small := filepath.Join(dir, "big.pdf"), filepath.Join(dir, "small.txt")
		bigData := bytes.Repeat([]byte("p"), protocol.InlineMax/2+10)
		if os.WriteFile(big, bigData, 0o600) != nil || os.WriteFile(small, []byte("hello"), 0o600) != nil {
			t.Fatal("write")
		}
		d := &attachmentDaemon{}
		f := d.fake()
		if code, _, errOut := runCapturing(f, "", "mail", "send", "--to", "a@example.org", "--attachments", big, "--attachments", big, "--attachments", small); code != exitDone {
			t.Fatalf("exit %d %s", code, errOut)
		}
		sent := f.sent[len(f.sent)-1]
		var list []map[string]string
		if sent.Command != "mail.send" || json.Unmarshal([]byte(sent.Params["attachments"]), &list) != nil || len(list) != 3 {
			t.Fatalf("sent %+v", sent)
		}
		for i, obj := range list {
			if obj["data"] != "" || obj["upload"] == "" {
				t.Errorf("%d: %v", i, obj)
			}
		}
		if list[0]["name"] != "big.pdf" || len(d.uploaded) != 3 || !bytes.Equal(d.uploaded[0], bigData) || string(d.uploaded[2]) != "hello" {
			t.Errorf("names %v, uploaded %d", list, len(d.uploaded))
		}
		under := (&attachmentDaemon{}).fake()
		if code, _, _ := runCapturing(under, "", "mail", "send", "--to", "a@example.org", "--attachments", small); code != exitDone || len(under.sent) != 1 {
			t.Fatalf("exit %d, sent %d", code, len(under.sent))
		}
		var inline []map[string]string
		if json.Unmarshal([]byte(under.sent[0].Params["attachments"]), &inline) != nil || len(inline) != 1 ||
			inline[0]["data"] != base64.StdEncoding.EncodeToString([]byte("hello")) || inline[0]["upload"] != "" {
			t.Errorf("under the limit goes inline: %+v", under.sent[0].Params)
		}
		refused := (&attachmentDaemon{}).fake()
		refused.answer = func(protocol.CommandRequest) protocol.Event {
			return protocol.Event{Type: protocol.TypeError, JobID: "j1", Code: "too_large"}
		}
		huge := filepath.Join(dir, "huge.bin")
		if os.WriteFile(huge, make([]byte, protocol.InlineMax+1), 0o600) != nil {
			t.Fatal("write")
		}
		if code, _, _ := runCapturing(refused, "", "mail", "send", "--to", "a@example.org", "--attachments", huge); code != exitFailed {
			t.Errorf("a refused upload: exit %d", code)
		}
		for _, req := range refused.sent {
			if req.Command == "mail.send" {
				t.Error("the command was sent after a refused upload")
			}
		}
	}) {
		return
	}

	if !t.Run("a file the catalog names is saved, never printed, under --out, a dated name, or standard output", func(t *testing.T) {
		report := []byte("accounts 1\nsync ok\n")
		f := newFake()
		fileCommand(f, "diagnostics.export", "diagnostics export", "archive", "outwright-diagnostics.txt", report)
		sub := t.TempDir()
		t.Chdir(sub)
		code, out, _ := runCapturing(f, "", "diagnostics", "export")
		entries, _ := os.ReadDir(sub)
		if code != exitDone || strings.Contains(out, "accounts 1") || len(entries) != 1 ||
			!strings.HasPrefix(entries[0].Name(), "outwright-diagnostics-") || !strings.HasSuffix(entries[0].Name(), ".txt") {
			t.Fatalf("exit %d, %q, wrote %v", code, out, entries)
		}
		path := filepath.Join(sub, "report.txt")
		if code, _, _ := runCapturing(f, "", "diagnostics", "export", "--out", path); code != exitDone {
			t.Fatalf("--out: exit %d", code)
		}
		if got, _ := os.ReadFile(path); !bytes.Equal(got, report) {
			t.Errorf("--out holds %q", got)
		}
		if code, _, _ := runCapturing(f, "", "diagnostics", "export", "--out", path); code == exitDone {
			t.Error("wrote over a file there")
		}
		before, _ := os.ReadDir(sub)
		code, out, _ = runCapturing(f, "", "diagnostics", "export", "--out", "-")
		if after, _ := os.ReadDir(sub); code != exitDone || out != string(report) || len(after) != len(before) {
			t.Errorf("--out -: exit %d, stdout %q, files %d then %d", code, out, len(before), len(after))
		}
	}) {
		return
	}

	t.Run("a setup file is exported with the passphrase typed twice and never shown, and imported in pieces with the passphrase read", func(t *testing.T) {
		sub := t.TempDir()
		t.Chdir(sub)
		file := bytes.Repeat([]byte("sealed setup bytes "), chunk/8)
		path := filepath.Join(sub, "mac.outwright-setup")
		const passphrase = "abacus abdomen abdominal abide abiding ability ablaze able"
		const twice = passphrase + "\n" + passphrase + "\n"
		f := withExport(file)
		if code, _, _ := runCapturing(f, "\n", "setup", "export", "--out", path); code == exitDone || len(f.sent) != 0 {
			t.Fatalf("nothing typed: exit %d, sent %d", code, len(f.sent))
		}
		code, out, errOut := runCapturing(f, twice, "setup", "export", "--out", path)
		got, err := os.ReadFile(path)
		if code != exitDone || err != nil || !bytes.Equal(got, file) {
			t.Fatalf("exit %d: %s, %v", code, errOut, err)
		}
		if info, _ := os.Stat(path); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Errorf("mode %v", info.Mode())
		}
		if shown := out + errOut; strings.Contains(shown, passphrase) || strings.Contains(shown, base64.StdEncoding.EncodeToString(file)) {
			t.Errorf("the passphrase or the file reached the terminal: %q", shown)
		}
		if p := f.sent[0].Params; p["out"] != "" || p["force"] != "" || p["passphrase"] != passphrase {
			t.Errorf("the CLI's own options reached the daemon: %v", p)
		}
		if n := len(f.sent); n < 3 || f.sent[n-1].Command != "transfer.download" {
			t.Errorf("the file was not read in pieces: %d sent", n)
		}
		again := withExport([]byte("another"))
		if code, _, _ := runCapturing(again, twice, "setup", "export", "--out", path); code != exitUsage || len(again.sent) != 0 {
			t.Fatalf("over a file that is there: exit %d, sent %d", code, len(again.sent))
		}
		if code, _, _ := runCapturing(again, twice, "setup", "export", "--out", path, "--force"); code != exitDone {
			t.Fatalf("--force: exit %d", code)
		}
		if got, _ := os.ReadFile(path); string(got) != "another" {
			t.Errorf("--force left %q", got)
		}
		if code, out, errOut := runCapturing(withExport([]byte("sealed")), twice, "setup", "export", "--out", "-"); code != exitDone || out != "sealed" || strings.Contains(errOut, "abacus") {
			t.Errorf("--out -: exit %d, stdout %q, stderr %q", code, out, errOut)
		}
		if code, _, _ := runCapturing(withExport([]byte("sealed")), twice, "setup", "export"); code != exitDone {
			t.Fatalf("a dated name: exit %d", code)
		}
		var dated []string
		entries, _ := os.ReadDir(sub)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "outwright-setup-") && strings.HasSuffix(e.Name(), ".outwright-setup") {
				dated = append(dated, e.Name())
			}
		}
		if len(dated) != 1 {
			t.Errorf("a dated name of its own: %v", entries)
		}

		d := &setupDaemon{}
		g := d.fake()
		if code, errOut := runWithInput(t, g, passphrase+"\n", "setup", "import", path); code != 0 || len(g.sent) < 2 {
			t.Fatalf("import: exit %d, %q", code, errOut)
		}
		final := g.sent[len(g.sent)-1]
		if final.Command != "setup.import" || final.Params["upload"] != "up-token" || final.Params["data"] != "" || final.Params["passphrase"] != passphrase {
			t.Errorf("sent %+v", final)
		}
		if got, _ := os.ReadFile(path); !bytes.Equal(d.uploaded, got) {
			t.Errorf("uploaded %d octets of %d", len(d.uploaded), len(got))
		}
		for _, req := range g.sent {
			if len(req.Params["data"]) >= 1<<20 {
				t.Errorf("%s carried %d octets in one message", req.Command, len(req.Params["data"]))
			}
		}
		if code, _ := runWithInput(t, d.fake(), "x\n", "setup", "import", path+".missing"); code != exitUsage {
			t.Errorf("a missing file: exit %d", code)
		}
		huge := filepath.Join(sub, "huge.owsetup")
		if err := os.WriteFile(huge, make([]byte, protocol.SetupMaxFile+1), 0o600); err != nil {
			t.Fatal(err)
		}
		h := (&setupDaemon{}).fake()
		if code, _ := runWithInput(t, h, "x\n", "setup", "import", huge); code != exitUsage || len(h.sent) != 0 {
			t.Errorf("a file over the largest: exit %d, sent %d", code, len(h.sent))
		}
	})
}
