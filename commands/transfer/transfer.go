// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package transfer is how a file larger than a message comfortably carries moves between a
// client and the daemon: in pieces of protocol.TransferChunk. A command that answers such a file
// offers it as a download, read through transfer.download; a command that takes one takes an
// upload sent through transfer.upload. Both are held in memory, bounded, and go once used or
// left alone too long.
package transfer

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
)

const (
	// maxHeld is how many downloads the daemon holds at once, and how many uploads one connection
	// may have under way, room for a message's every attachment. One more download ends the
	// oldest; one more upload is refused. A connection that closes lets go of its uploads.
	maxHeld = 128
	// maxHeldBytes is how many octets the downloads held may take together, and the uploads one
	// connection has under way by the sizes they say. A download that would go over ends the
	// oldest until it fits; an upload that would is refused, and ends no one's.
	maxHeldBytes = 64 << 20
	// maxUploads and maxUploadBytes bound the uploads of every connection together, by the sizes
	// they say: past them an upload is refused, and ends no one's.
	maxUploads     = 2 * maxHeld
	maxUploadBytes = 2 * maxHeldBytes
	// idle is how long a file waits untouched before it goes.
	idle = 10 * time.Minute
)

// errNoTransfer is a download or upload the daemon does not hold: never made, read to its end,
// taken, or gone after waiting.
var errNoTransfer = commands.Fail(protocol.CodeNotFound, "no such download or upload; start again")

// Transfers is the files the daemon holds between pieces: a file offered, until its last piece
// is read, and a file coming in, until the command that names it takes it. Each is named by a
// random token that only the client that started it learns.
type Transfers struct {
	mu   sync.Mutex
	held map[string]*file
	// bytes and downloads are the octets and the number of the downloads held.
	bytes, downloads int
	now              func() time.Time
	timer            *time.Timer
	// limits are the bounds above; New sets today's, a test sets small ones.
	limits limits
}

// limits are maxHeld, maxHeldBytes, maxUploads and maxUploadBytes.
type limits struct{ held, heldBytes, uploads, uploadBytes int }

type file struct {
	data     []byte
	size     int
	download bool
	// conn is the connection an upload came on.
	conn    string
	touched time.Time
}

// errUploadsFull is a connection starting an upload past what its uploads under way may hold.
var errUploadsFull = commands.Fail(protocol.CodeTooLarge, "the uploads under way hold as much as they may; finish them or wait")

// New is an empty set of transfers.
func New() *Transfers {
	return &Transfers{held: map[string]*file{}, now: time.Now,
		limits: limits{held: maxHeld, heldBytes: maxHeldBytes, uploads: maxUploads, uploadBytes: maxUploadBytes}}
}

// Offer holds data as a download and answers its token, ending the oldest downloads to make
// room; an upload under way is never ended for it.
func (ts *Transfers) Offer(data []byte) string {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.evict()
	for ts.downloads > 0 && (ts.downloads >= ts.limits.held || ts.bytes+len(data) > ts.limits.heldBytes) {
		oldest := ""
		for k, v := range ts.held {
			if v.download && (oldest == "" || v.touched.Before(ts.held[oldest].touched)) {
				oldest = k
			}
		}
		ts.drop(oldest)
	}
	return ts.hold(&file{data: data, size: len(data), download: true})
}

// begin holds a new upload of size octets on conn and answers its token; refused when conn's
// uploads under way would pass maxHeld or maxHeldBytes, or every connection's together
// maxUploads or maxUploadBytes. Nothing is set aside for the octets still to come.
func (ts *Transfers) begin(conn string, size int) (string, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.evict()
	count, sizes, all, allSizes := 0, 0, 0, 0
	for _, f := range ts.held {
		if f.download {
			continue
		}
		all++
		allSizes += f.size
		if f.conn == conn {
			count++
			sizes += f.size
		}
	}
	if count >= ts.limits.held || sizes+size > ts.limits.heldBytes || all >= ts.limits.uploads || allSizes+size > ts.limits.uploadBytes {
		return "", errUploadsFull
	}
	return ts.hold(&file{size: size, conn: conn}), nil
}

// hold holds f under a new token; ts.mu is held.
func (ts *Transfers) hold(f *file) string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // crypto/rand.Read never fails
	token := hex.EncodeToString(b)
	f.touched = ts.now()
	ts.held[token] = f
	if f.download {
		ts.bytes += f.size
		ts.downloads++
	}
	if ts.timer == nil {
		ts.timer = time.AfterFunc(idle, ts.sweep)
	}
	return token
}

// drop lets a file go; ts.mu is held.
func (ts *Transfers) drop(token string) {
	if f, ok := ts.held[token]; ok {
		if f.download {
			ts.bytes -= f.size
			ts.downloads--
		}
		delete(ts.held, token)
	}
}

// evict drops what waited too long; ts.mu is held.
func (ts *Transfers) evict() {
	for k, v := range ts.held {
		if ts.now().Sub(v.touched) > idle {
			ts.drop(k)
		}
	}
}

// sweep drops what waited too long without anyone touching the transfers, and looks again later
// while anything is held.
func (ts *Transfers) sweep() {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.evict()
	ts.timer = nil
	if len(ts.held) > 0 {
		ts.timer = time.AfterFunc(idle, ts.sweep)
	}
}

// count is how many files are held.
func (ts *Transfers) count() int {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return len(ts.held)
}

// get is the file token names, of the kind asked; ts.mu is held.
func (ts *Transfers) get(token string, download bool) (*file, bool) {
	ts.evict()
	f, ok := ts.held[token]
	if !ok || f.download != download {
		return nil, false
	}
	f.touched = ts.now()
	return f, true
}

// piece is the download's octets from offset, at most protocol.TransferChunk; the last piece
// read ends the download.
func (ts *Transfers) piece(token string, offset int) ([]byte, int, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	f, ok := ts.get(token, true)
	if !ok {
		return nil, 0, errNoTransfer
	}
	// An empty file is one empty last piece at offset 0.
	if offset < 0 || offset >= f.size && (offset != 0 || f.size != 0) {
		return nil, 0, commands.Fail(protocol.CodeResolveFailed, "the offset is outside the file")
	}
	end := min(offset+protocol.TransferChunk, f.size)
	out := f.data[offset:end]
	if end == f.size {
		ts.drop(token)
	}
	return out, f.size, nil
}

// put appends a piece to the upload at offset, which must be where the file so far ends.
func (ts *Transfers) put(token string, offset int, data []byte) (int, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	f, ok := ts.get(token, false)
	if !ok {
		return 0, errNoTransfer
	}
	if offset != len(f.data) || len(data) > f.size-len(f.data) {
		return 0, commands.Fail(protocol.CodeResolveFailed, "the piece is not the file's next")
	}
	f.data = append(f.data, data...)
	return len(f.data), nil
}

// Take is a whole upload, which goes from the daemon's hold: the command that names it takes it
// as its job starts, so it is gone however the job ends.
func (ts *Transfers) Take(token string) ([]byte, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	f, ok := ts.get(token, false)
	if !ok {
		return nil, errNoTransfer
	}
	if len(f.data) != f.size {
		return nil, commands.Fail(protocol.CodeResolveFailed, "the upload is not complete")
	}
	ts.drop(token)
	return f.data, nil
}

// DownloadAnswer is transfer.download's answer: a piece of the file from offset, and the file's
// size.
type DownloadAnswer struct {
	Data   string `json:"data"`
	Offset int    `json:"offset"`
	Size   int    `json:"size"`
}

// UploadAnswer is transfer.upload's answer: the upload it started (on the first piece alone; the
// client names it from then on), and how much of the file it holds.
type UploadAnswer struct {
	Upload   string `json:"upload,omitempty"`
	Received int    `json:"received"`
}

const group = "Daemon"

// Commands is transfer.download and transfer.upload: reads (they write nothing to the owner's
// data and ask nothing), named by no CLI path, never for agents, whose answers are limited to a
// budget a piece does not fit.
func Commands(ts *Transfers) []commands.Spec {
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "transfer.download", Title: "Read a file in pieces", Group: group,
				Summary: "A piece of a file a command answered as a download, from offset; the last piece read ends the download.",
				Class:   protocol.ClassRead, Read: true, NotForAgents: true, CLI: true,
				Params: []protocol.Param{
					{Name: "download", Kind: protocol.KindString, Required: true, Secret: true},
					{Name: "offset", Kind: protocol.KindInt, Default: "0"},
				},
				Trusted: []string{"data", "offset", "size"},
			},
			Run: func(_ context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
				offset, _ := strconv.Atoi(req.Params["offset"])
				data, size, err := ts.piece(req.Params["download"], offset)
				if err != nil {
					return commands.Result{}, err
				}
				return commands.Result{Payload: DownloadAnswer{Data: base64.StdEncoding.EncodeToString(data), Offset: offset, Size: size}}, nil
			},
		},
		{
			Command: protocol.Command{
				Name: "transfer.upload", Title: "Send a file in pieces", Group: group,
				Summary: "A piece of a file for a command that takes an upload: the first starts an upload of size bytes, each next one names it and goes on where the last ended.",
				Class:   protocol.ClassRead, Read: true, NotForAgents: true, CLI: true,
				Params: []protocol.Param{
					{Name: "upload", Kind: protocol.KindString, Secret: true},
					{Name: "size", Kind: protocol.KindInt},
					{Name: "offset", Kind: protocol.KindInt, Default: "0"},
					{Name: "data", Kind: protocol.KindData, Required: true},
				},
				Trusted: []string{"upload", "received"},
			},
			Run: func(_ context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
				text := req.Params["data"]
				if base64.StdEncoding.DecodedLen(len(text)) > protocol.TransferChunk+2 {
					return commands.Result{}, commands.Fail(protocol.CodeTooLarge, "a piece is at most %d KB", protocol.TransferChunk/1000)
				}
				data, err := base64.StdEncoding.DecodeString(text)
				if err != nil {
					return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "the piece can't be read")
				}
				if len(data) > protocol.TransferChunk {
					return commands.Result{}, commands.Fail(protocol.CodeTooLarge, "a piece is at most %d KB", protocol.TransferChunk/1000)
				}
				offset, _ := strconv.Atoi(req.Params["offset"])
				token, started := req.Params["upload"], ""
				if token == "" {
					size, err := strconv.Atoi(req.Params["size"])
					switch {
					case err != nil || size < 0:
						return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "the first piece says the file's size")
					case size > protocol.TransferMaxFile:
						return commands.Result{}, commands.Fail(protocol.CodeTooLarge, "the file is larger than the %d MB a transfer holds", protocol.TransferMaxFile/1000000)
					}
					if token, err = ts.begin(req.Conn, size); err != nil {
						return commands.Result{}, err
					}
					started = token
				}
				received, err := ts.put(token, offset, data)
				if err != nil {
					if started != "" {
						ts.mu.Lock()
						ts.drop(started)
						ts.mu.Unlock()
					}
					return commands.Result{}, err
				}
				return commands.Result{Payload: UploadAnswer{Upload: started, Received: received}}, nil
			},
		},
	}
}

// ConnEnded lets go of the uploads the connection had under way: no one can name them any more.
func (ts *Transfers) ConnEnded(conn string) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for k, f := range ts.held {
		if !f.download && f.conn == conn {
			ts.drop(k)
		}
	}
}
