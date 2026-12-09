// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import "golang.org/x/crypto/blake2b"

// Blake2b is the unkeyed BLAKE2b hash of data (RFC 7693), outputLength octets long (1 through
// 64), as Blake2b.swift computes it.
func Blake2b(data []byte, outputLength int) ([]byte, error) {
	if outputLength < 1 || outputLength > blake2b.Size {
		return nil, ErrMalformed
	}
	h, err := blake2b.New(outputLength, nil)
	if err != nil {
		return nil, ErrMalformed
	}
	h.Write(data)
	return h.Sum(nil), nil
}
