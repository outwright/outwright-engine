// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transfer

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
)

// clock is a time a test moves on.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTimed() (*Transfers, *clock) {
	c := &clock{t: time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC)}
	ts := New()
	ts.now = c.now
	return ts, c
}

func run(t *testing.T, ts *Transfers, name string, params map[string]string) (commands.Result, error) {
	t.Helper()
	r := commands.NewRegistry()
	for _, s := range Commands(ts) {
		r.Add(s)
	}
	spec, resolved, err := r.Resolve(name, params)
	if err != nil {
		t.Fatal(err)
	}
	return spec.Run(context.Background(), commands.Request{Params: resolved}, nil)
}

func decode[T any](t *testing.T, res commands.Result) T {
	t.Helper()
	var v T
	b, _ := json.Marshal(res.Payload)
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return v
}

// upload sends file through transfer.upload in pieces, answering the upload it is.
func upload(t *testing.T, ts *Transfers, file []byte) string {
	t.Helper()
	token := ""
	for offset := 0; offset < len(file) || offset == 0; offset += protocol.TransferChunk {
		params := map[string]string{"size": strconv.Itoa(len(file)), "offset": strconv.Itoa(offset),
			"data": base64.StdEncoding.EncodeToString(file[offset:min(offset+protocol.TransferChunk, len(file))])}
		if token != "" {
			params["upload"] = token
		}
		res, err := run(t, ts, "transfer.upload", params)
		if err != nil {
			t.Fatal(err)
		}
		if a := decode[UploadAnswer](t, res); token == "" {
			token = a.Upload
		}
		if len(file) == 0 {
			break
		}
	}
	return token
}

// download reads a download through transfer.download, each piece a message under 1 MiB.
func download(t *testing.T, ts *Transfers, token string, size int) []byte {
	t.Helper()
	var file []byte
	for len(file) < size {
		res, err := run(t, ts, "transfer.download", map[string]string{"download": token, "offset": strconv.Itoa(len(file))})
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := json.Marshal(res.Payload); len(b) >= 1<<20 {
			t.Fatalf("a piece of %d octets", len(b))
		}
		data, err := base64.StdEncoding.DecodeString(decode[DownloadAnswer](t, res).Data)
		if err != nil || len(data) == 0 {
			t.Fatalf("a piece: %v", err)
		}
		file = append(file, data...)
	}
	return file
}

func code(err error) string {
	var f *commands.Failure
	if errors.As(err, &f) {
		return f.Code
	}
	return ""
}

func noise(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// A file goes up and comes down in pieces and arrives whole; taken, or read to its end, it is
// gone.
func TestAFileMovesInPieces(t *testing.T) {
	ts := New()
	file := noise(3*protocol.TransferChunk + 17)
	up := upload(t, ts, file)
	got, err := ts.Take(up)
	if err != nil || !bytes.Equal(got, file) {
		t.Fatalf("took %d of %d: %v", len(got), len(file), err)
	}
	if _, err := ts.Take(up); code(err) != protocol.CodeNotFound {
		t.Errorf("taken twice: %v", err)
	}
	down := ts.Offer(file)
	if got := download(t, ts, down, len(file)); !bytes.Equal(got, file) {
		t.Fatal("the download did not arrive whole")
	}
	if _, err := run(t, ts, "transfer.download", map[string]string{"download": down}); code(err) != protocol.CodeNotFound {
		t.Errorf("read to its end, the download is still there: %v", err)
	}
	if n := ts.count(); n != 0 {
		t.Errorf("%d transfers held", n)
	}
}

// An upload over the largest file is refused before anything is kept; so is a piece over a
// piece's size, one out of order, and an upload that is not complete is not taken.
func TestAnUploadOutOfBoundsIsRefused(t *testing.T) {
	ts := New()
	piece := base64.StdEncoding.EncodeToString([]byte("abc"))
	_, err := run(t, ts, "transfer.upload", map[string]string{"size": strconv.Itoa(protocol.TransferMaxFile + 1), "data": piece})
	if code(err) != protocol.CodeTooLarge || ts.count() != 0 {
		t.Errorf("over the largest: %v, %d held", err, ts.count())
	}
	big := base64.StdEncoding.EncodeToString(make([]byte, protocol.TransferChunk+1))
	if _, err := run(t, ts, "transfer.upload", map[string]string{"size": "9999999", "data": big}); code(err) != protocol.CodeTooLarge || ts.count() != 0 {
		t.Errorf("a piece over a piece: %v, %d held", err, ts.count())
	}
	res, err := run(t, ts, "transfer.upload", map[string]string{"size": "6", "data": piece})
	if err != nil {
		t.Fatal(err)
	}
	up := decode[UploadAnswer](t, res).Upload
	if _, err := run(t, ts, "transfer.upload", map[string]string{"upload": up, "offset": "0", "data": piece}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a piece out of order: %v", err)
	}
	if _, err := ts.Take(up); code(err) != protocol.CodeResolveFailed {
		t.Errorf("an upload not complete: %v", err)
	}
}

// An upload left alone is cleaned up once it has waited too long, without anyone touching the
// transfers again; it is then gone.
func TestAnAbandonedUploadIsCleanedUp(t *testing.T) {
	ts, c := newTimed()
	up := upload(t, ts, []byte("half of a file"))
	c.t = c.t.Add(idle + time.Second)
	ts.sweep()
	if n := ts.count(); n != 0 {
		t.Fatalf("%d transfers held", n)
	}
	if _, err := ts.Take(up); code(err) != protocol.CodeNotFound {
		t.Errorf("an abandoned upload taken: %v", err)
	}
}

// The transfers held are bounded in count and in octets: one more ends the oldest.
func TestTheTransfersHeldAreBounded(t *testing.T) {
	ts, c := newTimed()
	first := ts.Offer([]byte("first"))
	for range maxHeld {
		c.t = c.t.Add(time.Millisecond)
		ts.Offer([]byte("more"))
	}
	if n := ts.count(); n != maxHeld {
		t.Errorf("%d held", n)
	}
	if _, err := run(t, ts, "transfer.download", map[string]string{"download": first}); code(err) != protocol.CodeNotFound {
		t.Errorf("the oldest is still there: %v", err)
	}

	ts, c = newTimed()
	big := make([]byte, protocol.TransferMaxFile)
	oldest := ts.Offer(big)
	for range maxHeldBytes / protocol.TransferMaxFile {
		c.t = c.t.Add(time.Millisecond)
		ts.Offer(big)
	}
	if ts.bytes > maxHeldBytes {
		t.Errorf("%d octets held", ts.bytes)
	}
	if _, err := run(t, ts, "transfer.download", map[string]string{"download": oldest}); code(err) != protocol.CodeNotFound {
		t.Errorf("the oldest is still there: %v", err)
	}
}

// An empty file comes down as one empty last piece, which ends the download.
func TestAnEmptyDownloadIsOneEmptyPiece(t *testing.T) {
	ts := New()
	down := ts.Offer(nil)
	res, err := run(t, ts, "transfer.download", map[string]string{"download": down})
	if err != nil {
		t.Fatal(err)
	}
	if a := decode[DownloadAnswer](t, res); a.Data != "" || a.Offset != 0 || a.Size != 0 {
		t.Errorf("answer %+v", a)
	}
	if _, err := run(t, ts, "transfer.download", map[string]string{"download": down}); code(err) != protocol.CodeNotFound {
		t.Errorf("read to its end, the download is still there: %v", err)
	}
	if n := ts.count(); n != 0 {
		t.Errorf("%d transfers held", n)
	}
}

// runOn is run on the connection conn.
func runOn(t *testing.T, ts *Transfers, conn, name string, params map[string]string) (commands.Result, error) {
	t.Helper()
	r := commands.NewRegistry()
	for _, s := range Commands(ts) {
		r.Add(s)
	}
	spec, resolved, err := r.Resolve(name, params)
	if err != nil {
		t.Fatal(err)
	}
	return spec.Run(context.Background(), commands.Request{Params: resolved, Conn: conn}, nil)
}

// One connection's uploads never end another's: a connection starting more than it may hold is
// refused, and the upload another connection has under way goes on. An upload holds the octets
// it was sent, never the size it says it will be.
func TestUploadCannotEvictAnotherConnectionsTransfer(t *testing.T) {
	ts := New()
	piece := noise(protocol.TransferChunk)
	first := func(conn string) (string, error) {
		res, err := runOn(t, ts, conn, "transfer.upload", map[string]string{"size": strconv.Itoa(protocol.TransferMaxFile),
			"data": base64.StdEncoding.EncodeToString(piece)})
		if err != nil {
			return "", err
		}
		return decode[UploadAnswer](t, res).Upload, nil
	}
	a, err := first("a")
	if err != nil {
		t.Fatal(err)
	}
	refused := 0
	for range 3 {
		if _, err := first("b"); err != nil {
			if code(err) != protocol.CodeTooLarge {
				t.Errorf("b refused with %v", err)
			}
			refused++
		}
	}
	if refused == 0 {
		t.Error("b was let hold three of the largest files")
	}
	if _, err := runOn(t, ts, "a", "transfer.upload", map[string]string{"upload": a, "offset": strconv.Itoa(len(piece)),
		"data": base64.StdEncoding.EncodeToString(piece)}); err != nil {
		t.Errorf("a's upload after b's: %v", err)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	f, ok := ts.held[a]
	if !ok {
		t.Fatal("a's upload is gone")
	}
	if cap(f.data) >= protocol.TransferMaxFile {
		t.Errorf("a's upload of %d octets so far holds room for %d", len(f.data), cap(f.data))
	}
}

// startOn starts an upload of the largest file on conn, sending its first piece.
func startOn(t *testing.T, ts *Transfers, conn string) (string, error) {
	t.Helper()
	res, err := runOn(t, ts, conn, "transfer.upload", map[string]string{"size": strconv.Itoa(protocol.TransferMaxFile),
		"data": base64.StdEncoding.EncodeToString(noise(protocol.TransferChunk))})
	if err != nil {
		return "", err
	}
	return decode[UploadAnswer](t, res).Upload, nil
}

// The uploads of every connection together are bounded too: many connections each within their
// own bound are refused past it, and nothing under way is ended for them.
func TestUploadsOfEveryConnectionAreBoundedTogether(t *testing.T) {
	ts := New()
	var started []string
	refused := false
	for i := range 64 {
		up, err := startOn(t, ts, "conn"+strconv.Itoa(i))
		if err != nil {
			if code(err) != protocol.CodeTooLarge {
				t.Fatalf("refused with %v", err)
			}
			refused = true
			break
		}
		started = append(started, up)
	}
	if !refused {
		t.Fatalf("%d connections held the largest file each", len(started))
	}
	for _, up := range started {
		ts.mu.Lock()
		_, ok := ts.held[up]
		ts.mu.Unlock()
		if !ok {
			t.Error("an upload under way was ended")
		}
	}
}

// A connection that closes lets go of its uploads at once; another's stay.
func TestAClosedConnectionsUploadsGo(t *testing.T) {
	ts := New()
	a, err := startOn(t, ts, "a")
	must(t, err)
	b, err := startOn(t, ts, "b")
	must(t, err)
	ts.ConnEnded("a")
	if _, err := runOn(t, ts, "a", "transfer.upload", map[string]string{"upload": a, "offset": strconv.Itoa(protocol.TransferChunk),
		"data": base64.StdEncoding.EncodeToString(noise(1))}); code(err) != protocol.CodeNotFound {
		t.Errorf("the closed connection's upload: %v", err)
	}
	if _, err := runOn(t, ts, "b", "transfer.upload", map[string]string{"upload": b, "offset": strconv.Itoa(protocol.TransferChunk),
		"data": base64.StdEncoding.EncodeToString(noise(1))}); err != nil {
		t.Errorf("the other connection's upload: %v", err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
