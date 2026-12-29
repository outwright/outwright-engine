// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import "context"

// SignFunc asks the owner's own app, with the owner's presence, to work with this device's
// signing key: op says what (make the key, sign payload, forget it), reason why.
type SignFunc func(ctx context.Context, op, reason string, payload []byte) ([]byte, error)

type signKey struct{}

// WithSignFunc is ctx carrying f, for a part that needs a signature (a Pairer's hooks).
func WithSignFunc(ctx context.Context, f SignFunc) context.Context {
	return context.WithValue(ctx, signKey{}, f)
}

// SignFuncFrom is the SignFunc ctx carries.
func SignFuncFrom(ctx context.Context) (SignFunc, bool) {
	f, ok := ctx.Value(signKey{}).(SignFunc)
	return f, ok && f != nil
}
