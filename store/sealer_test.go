// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"os"
)

// fakeSealer stands for the full build's sealer: what it seals reads as no text (each byte turned
// over), bound to its row, and opened only by a sealer of the same key.
type fakeSealer struct {
	key     byte
	indexes bool
	broken  bool // Open fails, as for a value sealed under another device's key
}

var sealedMark = []byte("SEALED:")

func (x *fakeSealer) Seal(row int64, plain []byte) ([]byte, error) {
	out := append([]byte{}, sealedMark...)
	out = binary.BigEndian.AppendUint64(out, uint64(row))
	out = append(out, x.key)
	for _, b := range plain {
		out = append(out, ^b)
	}
	return out, nil
}

func (x *fakeSealer) Open(row int64, sealed []byte) ([]byte, bool) {
	n := len(sealedMark) + 9
	if x.broken || len(sealed) < n || !bytes.HasPrefix(sealed, sealedMark) ||
		binary.BigEndian.Uint64(sealed[len(sealedMark):]) != uint64(row) || sealed[n-1] != x.key {
		return nil, false
	}
	out := make([]byte, 0, len(sealed)-n)
	for _, b := range sealed[n:] {
		out = append(out, ^b)
	}
	return out, true
}

func (x *fakeSealer) Words(field WordField, text string) [][]byte {
	var out [][]byte
	for _, w := range SearchWords(text) {
		h := sha256.Sum256(append([]byte{byte(field), x.key}, w...))
		out = append(out, h[:])
	}
	return out
}

func (x *fakeSealer) Indexes() bool { return x.indexes }

// fileHolds is whether the store's file or its write-ahead log holds text anywhere, deleted pages
// included.
func (f *fixture) fileHolds(text string) bool {
	f.t.Helper()
	if _, err := f.s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		f.t.Fatal(err)
	}
	for _, p := range []string{f.path, f.path + "-wal"} {
		b, err := os.ReadFile(p)
		if err != nil && !os.IsNotExist(err) {
			f.t.Fatal(err)
		}
		if bytes.Contains(bytes.ToLower(b), bytes.ToLower([]byte(text))) {
			return true
		}
	}
	return false
}
