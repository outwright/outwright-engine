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

// A file moves in pieces of a chunk, the transfers held are bounded and cleaned up, and one
// connection's uploads never end another's.
func TestFilesMoveInPieces(t *testing.T) {
	ts, c := newTimed()
	file := noise(3*protocol.TransferChunk + 17)
	if !t.Run("a file of three pieces and a few octets goes up and comes down whole and is then gone", func(t *testing.T) {
		up := upload(t, ts, file)
		got, err := ts.Take(up)
		if err != nil || !bytes.Equal(got, file) {
			t.Fatalf("took %d of %d: %v", len(got), len(file), err)
		}
		if _, err := ts.Take(up); code(err) != protocol.CodeNotFound {
			t.Errorf("taken twice: %v", err)
		}
		down := ts.Offer(file[:protocol.TransferChunk+17])
		if got := download(t, ts, down, protocol.TransferChunk+17); !bytes.Equal(got, file[:protocol.TransferChunk+17]) {
			t.Fatal("the download did not arrive whole")
		}
		if _, err := run(t, ts, "transfer.download", map[string]string{"download": down}); code(err) != protocol.CodeNotFound {
			t.Errorf("read to its end, the download is still there: %v", err)
		}
		if n := ts.count(); n != 0 {
			t.Errorf("%d transfers held", n)
		}
	}) {
		return
	}
	if !t.Run("an empty file comes down as one empty last piece", func(t *testing.T) {
		down := ts.Offer(nil)
		res, err := run(t, ts, "transfer.download", map[string]string{"download": down})
		if err != nil {
			t.Fatal(err)
		}
		if a := decode[DownloadAnswer](t, res); a.Data != "" || a.Offset != 0 || a.Size != 0 {
			t.Errorf("answer %+v", a)
		}
		if n := ts.count(); n != 0 {
			t.Errorf("%d transfers held", n)
		}
	}) {
		return
	}
	if !t.Run("an upload over the largest file, a piece over a piece, a piece out of order and an incomplete upload are refused", func(t *testing.T) {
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
	}) {
		return
	}
	if !t.Run("an abandoned upload is cleaned up once the clock passes its life", func(t *testing.T) {
		up := upload(t, ts, []byte("half of a file"))
		c.t = c.t.Add(idle + time.Second)
		ts.sweep()
		if n := ts.count(); n != 0 {
			t.Fatalf("%d transfers held", n)
		}
		if _, err := ts.Take(up); code(err) != protocol.CodeNotFound {
			t.Errorf("an abandoned upload taken: %v", err)
		}
	}) {
		return
	}
	if !t.Run("the downloads held are bounded in count and in octets: one more ends the oldest", func(t *testing.T) {
		ts.limits = limits{held: 2, heldBytes: 2 * protocol.TransferChunk, uploads: 3, uploadBytes: 3 * protocol.TransferChunk}
		first := ts.Offer([]byte("first"))
		for range 2 {
			c.t = c.t.Add(time.Millisecond)
			ts.Offer([]byte("more"))
		}
		if n := ts.count(); n != 2 {
			t.Errorf("%d held", n)
		}
		if _, err := run(t, ts, "transfer.download", map[string]string{"download": first}); code(err) != protocol.CodeNotFound {
			t.Errorf("the oldest is still there: %v", err)
		}
		oldest := ts.Offer(make([]byte, protocol.TransferChunk))
		for range 2 {
			c.t = c.t.Add(time.Millisecond)
			ts.Offer(make([]byte, protocol.TransferChunk))
		}
		if ts.bytes > 2*protocol.TransferChunk {
			t.Errorf("%d octets held", ts.bytes)
		}
		if _, err := run(t, ts, "transfer.download", map[string]string{"download": oldest}); code(err) != protocol.CodeNotFound {
			t.Errorf("the oldest is still there: %v", err)
		}
	}) {
		return
	}
	ts = New()
	ts.limits = limits{held: 2, heldBytes: 2 * protocol.TransferChunk, uploads: 3, uploadBytes: 3 * protocol.TransferChunk}
	start := func(conn string) (string, error) {
		res, err := runOn(t, ts, conn, "transfer.upload", map[string]string{"size": strconv.Itoa(protocol.TransferChunk),
			"data": base64.StdEncoding.EncodeToString(noise(1))})
		if err != nil {
			return "", err
		}
		return decode[UploadAnswer](t, res).Upload, nil
	}
	var a, b []string
	if !t.Run("a connection starting more uploads than it may hold is refused, and another's goes on", func(t *testing.T) {
		for range 2 {
			up, err := start("a")
			must(t, err)
			a = append(a, up)
		}
		if _, err := start("a"); code(err) != protocol.CodeTooLarge {
			t.Errorf("a's third upload: %v", err)
		}
		up, err := start("b")
		must(t, err)
		b = append(b, up)
		if _, err := runOn(t, ts, "a", "transfer.upload", map[string]string{"upload": a[0], "offset": "1", "data": base64.StdEncoding.EncodeToString(noise(1))}); err != nil {
			t.Errorf("a's upload after b's: %v", err)
		}
		ts.mu.Lock()
		defer ts.mu.Unlock()
		if f := ts.held[a[0]]; f == nil || cap(f.data) >= protocol.TransferChunk {
			t.Errorf("an upload holds room for the size it says, not the octets it was sent: %v", f)
		}
	}) {
		return
	}
	if !t.Run("the uploads of every connection together are bounded, and nothing under way is ended for it", func(t *testing.T) {
		if _, err := start("c"); code(err) != protocol.CodeTooLarge {
			t.Fatalf("a fourth upload: %v", err)
		}
		for _, up := range append(a, b...) {
			ts.mu.Lock()
			_, ok := ts.held[up]
			ts.mu.Unlock()
			if !ok {
				t.Error("an upload under way was ended")
			}
		}
	}) {
		return
	}
	t.Run("a connection that closes lets go of its uploads at once and another's stay", func(t *testing.T) {
		ts.ConnEnded("a")
		if _, err := runOn(t, ts, "a", "transfer.upload", map[string]string{"upload": a[0], "offset": "2", "data": base64.StdEncoding.EncodeToString(noise(1))}); code(err) != protocol.CodeNotFound {
			t.Errorf("the closed connection's upload: %v", err)
		}
		if _, err := runOn(t, ts, "b", "transfer.upload", map[string]string{"upload": b[0], "offset": "1", "data": base64.StdEncoding.EncodeToString(noise(1))}); err != nil {
			t.Errorf("the other connection's upload: %v", err)
		}
	})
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

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
