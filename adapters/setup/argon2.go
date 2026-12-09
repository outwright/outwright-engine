// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import "golang.org/x/crypto/argon2"

// Argon2Parameters is the cost of an Argon2id derivation, as the setup file stores it (RFC 9106).
type Argon2Parameters struct {
	// Passes over the memory (t).
	Passes uint8
	// Lanes is the degree of parallelism (p).
	Lanes uint8
	// MemoryExponent: memory is 2 to the power of this many KiB.
	MemoryExponent uint8
}

// WriterParameters is what the writer uses: 3 passes, 4 lanes, 64 MiB (RFC 9106 section 4, the
// second recommended option).
var WriterParameters = Argon2Parameters{Passes: 3, Lanes: 4, MemoryExponent: 16}

const (
	maxArgon2Passes   = 10
	maxArgon2Lanes    = 8
	maxArgon2Exponent = 18
	maxArgon2Input    = 1 << 20
)

// Validated is p when it is valid and within what a reader accepts (at most 256 MiB, 10 passes,
// 8 lanes): ErrTooLarge above that, ErrMalformed for what is no valid cost.
func (p Argon2Parameters) Validated() (Argon2Parameters, error) {
	if p.Passes > maxArgon2Passes || p.Lanes > maxArgon2Lanes || p.MemoryExponent > maxArgon2Exponent {
		return p, ErrTooLarge
	}
	if p.Passes < 1 || p.Lanes < 1 || 1<<p.MemoryExponent < 8*int(p.Lanes) {
		return p, ErrMalformed
	}
	return p, nil
}

// Argon2id is the length-octet Argon2id (version 0x13) tag of password and salt, with no secret
// and no associated data, as Argon2.swift derives it. The salt is at least 8 octets and length
// 4 through 1024.
func Argon2id(password, salt []byte, p Argon2Parameters, length int) ([]byte, error) {
	valid, err := p.Validated()
	if err != nil {
		return nil, err
	}
	if length < 4 || length > 1024 || len(salt) < 8 {
		return nil, ErrMalformed
	}
	if len(password) > maxArgon2Input || len(salt) > maxArgon2Input {
		return nil, ErrTooLarge
	}
	return argon2.IDKey(password, salt, uint32(valid.Passes), 1<<valid.MemoryExponent, valid.Lanes, uint32(length)), nil
}
