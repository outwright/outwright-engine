// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/client/files"
	"github.com/outwright/outwright-engine/protocol"
)

// outFile is where a command that answers a file (setup export, attachment) writes it, and
// whether over one that is there: the CLI's own options, never sent to the daemon.
type outFile struct {
	path  string
	force bool
	// errOut is where what is said beside a file written to standard output (--out -) goes.
	errOut io.Writer
}

// stdout is the path that names standard output, as on any command line.
const stdout = "-"

// save writes data to the file, or to out for --out -.
func (f outFile) save(data []byte, out io.Writer) error {
	if f.path == stdout {
		_, err := out.Write(data)
		return err
	}
	return files.WritePrivate(f.path, data, f.force)
}

// said is where what a command says beside its file goes: standard error when the file is
// standard output.
func (f outFile) said(out io.Writer) io.Writer {
	if f.path == stdout && f.errOut != nil {
		return f.errOut
	}
	return out
}

// fileWriters are the commands whose file the CLI writes with --out.
var fileWriters = map[string]bool{"setup.export": true, "mail.attachment": true}

// takeOutFile takes --out <path> (or --out=<path>) and --force out of the words.
func takeOutFile(args []string) ([]string, outFile, error) {
	var f outFile
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--force":
			f.force = true
		case a == "--out":
			if i+1 == len(args) {
				return nil, f, errors.New("--out needs a path")
			}
			i++
			f.path = args[i]
		case strings.HasPrefix(a, "--out="):
			f.path = strings.TrimPrefix(a, "--out=")
		default:
			rest = append(rest, a)
		}
	}
	return rest, f, nil
}

// check refuses before anything is made: setup export with no file to write to, or a file there
// without --force.
func (f *outFile) check(command string) error {
	if f.path == "" && command == "setup.export" {
		// A dated name of its own, as every command that saves a file has.
		f.path = "outwright-setup-" + now().Format("2006-01-02-150405") + ".outwright-setup"
	}
	if _, err := os.Lstat(f.path); f.path != "" && f.path != stdout && err == nil && !f.force {
		return fmt.Errorf("%s is there already; --force writes over it", f.path)
	}
	return nil
}

// exportPayload is setup.export's answer as the CLI reads it.
type exportPayload struct {
	Download   string            `json:"download"`
	Size       int               `json:"size"`
	Passphrase string            `json:"passphrase"`
	Items      []json.RawMessage `json:"items"`
}

// writeExport reads the setup file the daemon made, keeps it readable by the owner alone, and
// tells the owner where it is and the passphrase made for it, once; the file's bytes never reach
// the terminal.
func (f outFile) writeExport(ctx context.Context, conn Conn, e protocol.Event, out io.Writer, asJSON bool) error {
	var p exportPayload
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		return fmt.Errorf("setup export: the daemon's answer does not read: %w", err)
	}
	if p.Size <= 0 || p.Size > protocol.SetupMaxFile {
		return fmt.Errorf("setup export: the daemon made a file of %d octets", p.Size)
	}
	data, err := files.Download(ctx, conn, p.Download, p.Size)
	if err != nil {
		return fmt.Errorf("setup export: %w", err)
	}
	if err := f.save(data, out); err != nil {
		return fmt.Errorf("setup export: %w", err)
	}
	out = f.said(out)
	if asJSON {
		b, _ := json.Marshal(map[string]string{"out": f.path, "passphrase": p.Passphrase})
		fmt.Fprintln(out, string(b))
		return nil
	}
	// The daemon's answer is not shown: what it says is here, from the payload, and the passphrase
	// once.
	fmt.Fprintf(out, "Made a setup file of %d items, written to %s\n", len(p.Items), f.path)
	if p.Passphrase != "" {
		fmt.Fprintln(out, "Its passphrase, shown only now:", p.Passphrase)
	}
	return nil
}

// attachmentPayload is mail.attachment's answer as the CLI reads it.
type attachmentPayload struct {
	Name     string `json:"name"`
	Size     int    `json:"size"`
	Data     string `json:"data"`
	Download string `json:"download"`
}

// writeAttachment writes the attachment the daemon answered, inline or read in pieces, to the
// file --out names, readable by the owner alone, and answers whether it wrote it. Without --out
// an attachment that came inline is not written (it is shown as the daemon answered it); one that
// came as a download is not read, and --out is asked for.
func (f outFile) writeAttachment(ctx context.Context, conn Conn, e protocol.Event, out io.Writer, asJSON bool) (bool, error) {
	var p attachmentPayload
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		return false, fmt.Errorf("attachment: the daemon's answer does not read: %w", err)
	}
	if f.path == "" {
		f.path = files.Name(p.Name, "attachment")
		if _, err := os.Lstat(f.path); err == nil && !f.force {
			if p.Download != "" {
				files.EndDownload(ctx, conn, p.Download, p.Size)
			}
			return false, fmt.Errorf("%s is here already; add --force to replace it, or --out to save it elsewhere", f.path)
		}
	}
	data, err := base64.StdEncoding.DecodeString(p.Data)
	if p.Download != "" {
		data, err = files.Download(ctx, conn, p.Download, p.Size)
	}
	if err != nil {
		return false, fmt.Errorf("attachment: %w", err)
	}
	if err := f.save(data, out); err != nil {
		return false, fmt.Errorf("attachment: %w", err)
	}
	if f.path == stdout {
		return true, nil
	}
	files.MarkDownloaded(f.path)
	if asJSON {
		b, _ := json.Marshal(map[string]any{"out": f.path, "size": len(data)})
		fmt.Fprintln(out, string(b))
		return true, nil
	}
	fmt.Fprintf(out, "Saved %s (%s).\n", f.path, size(len(data)))
	return true, nil
}

// writeFile writes the file a command's answer carries in the field file names to --out, or to
// file's name with the day and time put before its extension, here.
func (f outFile) writeFile(e protocol.Event, file protocol.CLIFile, out io.Writer, asJSON bool) error {
	var p map[string]json.RawMessage
	var text string
	if err := json.Unmarshal(e.Payload, &p); err != nil || json.Unmarshal(p[file.Field], &text) != nil {
		return errors.New("the daemon's answer does not read")
	}
	data, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return errors.New("the daemon's answer does not read")
	}
	if f.path == "" {
		name := files.Name(file.Name, "outwright")
		ext := filepath.Ext(name)
		f.path = strings.TrimSuffix(name, ext) + "-" + now().Format("2006-01-02-150405") + ext
	}
	if err := f.save(data, out); err != nil {
		return err
	}
	if f.path == stdout {
		return nil
	}
	if asJSON {
		b, _ := json.Marshal(map[string]any{"out": f.path, "size": len(data)})
		fmt.Fprintln(out, string(b))
		return nil
	}
	fmt.Fprintf(out, "Saved %s (%s).\n", f.path, size(len(data)))
	return nil
}

// isImport is whether the words run setup import.
func isImport(args []string) bool {
	return len(args) >= 2 && args[0] == "setup" && args[1] == "import"
}

// takeImportFile takes setup import's file out of its words and reads it: the daemon is never
// given a path. A file over the format's largest is refused before anything is sent.
func takeImportFile(args []string) ([]string, []byte, error) {
	if !isImport(args) || wantsHelp(args[2:]) {
		return args, nil, nil
	}
	if len(args) != 3 || strings.HasPrefix(args[2], "--") {
		return nil, nil, errors.New("usage: outwright setup import <file>")
	}
	f, err := os.Open(args[2])
	if err != nil {
		return nil, nil, fmt.Errorf("setup import: the file can't be read: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, protocol.SetupMaxFile+1))
	switch {
	case err != nil:
		return nil, nil, fmt.Errorf("setup import: the file can't be read: %w", err)
	case len(data) > protocol.SetupMaxFile:
		return nil, nil, fmt.Errorf("setup import: the file is larger than a setup file can be (%d MiB)", protocol.SetupMaxFile>>20)
	}
	return args[:2], data, nil
}

// uploadFile sends a file to the daemon in pieces (transfer.upload), answering the upload.
func uploadFile(ctx context.Context, conn Conn, data []byte) (string, error) {
	token := ""
	for offset := 0; offset < len(data) || offset == 0; offset += protocol.TransferChunk {
		params := map[string]string{"size": strconv.Itoa(len(data)), "offset": strconv.Itoa(offset),
			"data": base64.StdEncoding.EncodeToString(data[offset:min(offset+protocol.TransferChunk, len(data))])}
		if token != "" {
			params["upload"] = token
		}
		end, err := conn.Run(ctx, protocol.CommandRequest{Command: "transfer.upload", Params: params}, nil)
		if err != nil {
			return "", fmt.Errorf("sending the file: %w", err)
		}
		if end.Type != protocol.TypeResult {
			return "", fmt.Errorf("sending the file: %s", end.Msg)
		}
		var answer struct {
			Upload string `json:"upload"`
		}
		if err := json.Unmarshal(end.Payload, &answer); err != nil || token == "" && answer.Upload == "" {
			return "", errors.New("sending the file: the daemon's answer does not read")
		}
		if token == "" {
			token = answer.Upload
		}
		if len(data) == 0 {
			break
		}
	}
	return token, nil
}
