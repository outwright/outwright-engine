// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"fmt"
	"log/slog"
)

const hidden = "<secret>"

// Secret is a password or token held in memory. Printed, formatted with any verb, logged or
// encoded it is "<secret>"; only Reveal gives the value, at the one place it is written to a
// server.
//
// The value sits behind a pointer: fmt and slog print a struct's unexported fields without
// calling their methods, and a pointer in one prints as an address, never as what it points to.
type Secret struct {
	value *string
}

// NewSecret holds a value.
func NewSecret(s string) Secret { return Secret{value: &s} }

// Reveal is the value.
func (s Secret) Reveal() string {
	if s.value == nil {
		return ""
	}
	return *s.value
}

// IsZero is whether no value is held.
func (s Secret) IsZero() bool { return s.Reveal() == "" }

func (s Secret) String() string               { return hidden }
func (s Secret) GoString() string             { return hidden }
func (s Secret) Format(f fmt.State, _ rune)   { _, _ = f.Write([]byte(hidden)) }
func (s Secret) LogValue() slog.Value         { return slog.StringValue(hidden) }
func (s Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + hidden + `"`), nil }
func (s Secret) MarshalText() ([]byte, error) { return []byte(hidden), nil }
