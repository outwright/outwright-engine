// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"

	"github.com/outwright/outwright-engine/store"
)

// testSealer stands for the full build's sealer, which the shipped build always sets: what it seals reads as no text (each byte turned over), bound to its row,
// and its fingerprints of words are made, as while Plus holds search in encrypted mail. The
// measurements run with it, so they measure the build that ships.
type testSealer struct{}

var testSealedMark = []byte("SEALED:")

func (testSealer) Seal(row int64, plain []byte) ([]byte, error) {
	out := binary.BigEndian.AppendUint64(append([]byte{}, testSealedMark...), uint64(row))
	for _, b := range plain {
		out = append(out, ^b)
	}
	return out, nil
}

func (testSealer) Open(row int64, sealed []byte) ([]byte, bool) {
	n := len(testSealedMark) + 8
	if len(sealed) < n || !bytes.HasPrefix(sealed, testSealedMark) || binary.BigEndian.Uint64(sealed[len(testSealedMark):]) != uint64(row) {
		return nil, false
	}
	out := make([]byte, 0, len(sealed)-n)
	for _, b := range sealed[n:] {
		out = append(out, ^b)
	}
	return out, true
}

func (testSealer) Words(field store.WordField, text string) [][]byte {
	var out [][]byte
	for _, w := range store.SearchWords(text) {
		h := sha256.Sum256(append([]byte{byte(field)}, w...))
		out = append(out, h[:])
	}
	return out
}

func (testSealer) Indexes() bool { return true }
