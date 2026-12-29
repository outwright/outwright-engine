// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package files writes the files a client is given by the daemon (an attachment, a setup file) on
// the owner's computer: read in pieces, named safely, readable by the owner alone.
package files

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/protocol"
)

// Runner runs a command on the daemon: the connection a client holds.
type Runner interface {
	Run(ctx context.Context, req protocol.CommandRequest, on func(protocol.Event)) (protocol.Event, error)
}

// downloadPayload is a piece transfer.download answers.
type downloadPayload struct {
	Data string `json:"data"`
}

// EndDownload lets the daemon let go of a download that is not read: its last piece is asked for.
func EndDownload(ctx context.Context, conn Runner, token string, size int) {
	if size > 0 {
		_, _ = conn.Run(ctx, protocol.CommandRequest{Command: "transfer.download",
			Params: map[string]string{"download": token, "offset": strconv.Itoa(size - 1)}}, nil)
	}
}

// Download reads a file the daemon answered as a download, in pieces (transfer.download).
func Download(ctx context.Context, conn Runner, token string, size int) ([]byte, error) {
	if size < 0 || size > protocol.TransferMaxFile {
		return nil, fmt.Errorf("the daemon answered a file of %d octets", size)
	}
	data := make([]byte, 0, size)
	for len(data) < size {
		end, err := conn.Run(ctx, protocol.CommandRequest{Command: "transfer.download",
			Params: map[string]string{"download": token, "offset": strconv.Itoa(len(data))}}, nil)
		if err != nil {
			return nil, fmt.Errorf("reading the file: %w", err)
		}
		if end.Type != protocol.TypeResult {
			return nil, fmt.Errorf("reading the file: %s", end.Msg)
		}
		var piece downloadPayload
		if err := json.Unmarshal(end.Payload, &piece); err != nil {
			return nil, fmt.Errorf("the file does not read: %w", err)
		}
		chunk, err := base64.StdEncoding.DecodeString(piece.Data)
		if err != nil || len(chunk) == 0 || len(chunk) > size-len(data) {
			return nil, errors.New("the file does not read")
		}
		data = append(data, chunk...)
	}
	return data, nil
}

// Name is a name someone else gave a file as a name alone, safe to save in the current folder:
// no folder, no control characters, no leading dot; fallback when nothing is left.
func Name(name, fallback string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(strings.Map(func(r rune) rune {
		if protocol.UnsafeToShow(r) || r == 0 {
			return -1
		}
		return r
	}, name))
	// No leading dot (a hidden file).
	name = strings.TrimLeft(strings.TrimSpace(name), ".")
	// What Windows refuses in a name.
	name = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>:"|?*`, r) {
			return '_'
		}
		return r
	}, name)
	// Trimmed again once cut: the cut may end the name right after a space or a dot.
	name = trimmedEnd(cut(trimmedEnd(name), maxName-len(devicePrefix)))
	if name == "" || name == "/" {
		return fallback
	}
	// Asked last, of the name as it is saved. Windows takes "con .txt" for the device too.
	stem, _, _ := strings.Cut(name, ".")
	if slices.Contains(windowsDevices, strings.ToLower(strings.TrimRight(stem, " "))) {
		name = devicePrefix + name
	}
	return name
}

// trimmedEnd is name without trailing dots and spaces, which Windows drops when it makes the file.
func trimmedEnd(name string) string { return strings.TrimRight(name, ". ") }

// cut is name in at most limit bytes, the extension kept when it is short, cut between characters.
func cut(name string, limit int) string {
	if len(name) <= limit {
		return name
	}
	ext := filepath.Ext(name)
	if len(ext) > limit/2 {
		ext = ""
	}
	stem := name[:len(name)-len(ext)]
	for len(stem)+len(ext) > limit {
		_, size := utf8.DecodeLastRuneInString(stem)
		stem = stem[:len(stem)-max(size, 1)]
	}
	return stem + ext
}

// devicePrefix makes a device's name an ordinary one; a name is cut with room for it.
const devicePrefix = "_"

// maxName is the longest file name saved, in bytes: under every file system's limit.
const maxName = 200

// windowsDevices are the names Windows keeps for its devices, whatever follows a dot.
var windowsDevices = []string{"con", "prn", "aux", "nul",
	"com1", "com2", "com3", "com4", "com5", "com6", "com7", "com8", "com9",
	"lpt1", "lpt2", "lpt3", "lpt4", "lpt5", "lpt6", "lpt7", "lpt8", "lpt9"}

// WritePrivate writes data to path with owner-only rights: never over a file there unless force,
// and then whole or not at all (a file beside it, renamed over it).
func WritePrivate(path string, data []byte, force bool) error {
	if !force {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, err = file.Write(data)
		if cerr := file.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			// Whole or not at all: a file cut short is not left behind.
			_ = os.Remove(path)
			return err
		}
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".outwright-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// SaveNew writes data into dir, owner-only, under name (made safe by Name), never over a file
// there: a name taken is followed by " (2)", " (3)" and on, before its extension. It answers the
// path written.
func SaveNew(dir, name string, data []byte) (string, error) {
	name = Name(name, "attachment")
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for n := 1; n <= maxTaken; n++ {
		candidate := name
		if n > 1 {
			candidate = stem + " (" + strconv.Itoa(n) + ")" + ext
		}
		path := filepath.Join(dir, candidate)
		err := WritePrivate(path, data, false)
		if err == nil {
			MarkDownloaded(path)
			return path, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("%s is taken %d times over in %s", name, maxTaken, dir)
}

// maxTaken is how many files of one name SaveNew writes beside each other before it gives up.
const maxTaken = 1000

// SavedFolder is the folder attachments an agent asks to save are written in, made when it is not
// there: Outwright's own in the owner's Downloads, so an agent never chooses where a file a sender
// made lands.
func SavedFolder() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, "Downloads", "Outwright")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// SavedName is the name an attachment an agent asks to save is written under: the message's and
// the attachment's number (from 1), and the sender's extension when it is a short plain one, so
// none of the sender's words are in its path.
func SavedName(message string, index int, senderName string) string {
	name := Name(message, "message") + " attachment " + strconv.Itoa(index+1)
	ext := strings.ToLower(filepath.Ext(Name(senderName, "")))
	if len(ext) >= 2 && len(ext) <= maxExt && strings.Trim(ext[1:], "abcdefghijklmnopqrstuvwxyz0123456789") == "" {
		name += ext
	}
	return name
}

// maxExt is the longest extension, its dot included, a saved attachment keeps.
const maxExt = 9
