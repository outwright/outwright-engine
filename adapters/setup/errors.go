// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

// Error is why reading or writing a setup, or moving one, failed. It carries no secret and no
// content of a file.
type Error uint8

const (
	// ErrMalformed is bytes that are not what the format says, or a value out of its range.
	ErrMalformed Error = iota + 1
	// ErrTooLarge is a size or cost above what is accepted.
	ErrTooLarge
	// ErrUnsupported is a version or algorithm this build does not take.
	ErrUnsupported
	// ErrWrongPassphrase is a passphrase that does not open the file.
	ErrWrongPassphrase
	// ErrUnavailable is a piece of the setup this device could not read (its secret store refused).
	ErrUnavailable
	// ErrHandshakeFailed is another side that does not hold the pairing code, or a message of the
	// move that was altered.
	ErrHandshakeFailed
	// ErrStopped is the other side cancelling the move.
	ErrStopped
	// ErrTimedOut is the other side not answering in time.
	ErrTimedOut
	// ErrConnectionLost is the connection to the other side ending.
	ErrConnectionLost
	// ErrWeakPassphrase is a passphrase of the owner's own that is too easy to guess.
	ErrWeakPassphrase
)

func (e Error) Error() string {
	switch e {
	case ErrMalformed:
		return "setup: malformed"
	case ErrTooLarge:
		return "setup: too large"
	case ErrUnsupported:
		return "setup: made by a newer version or in a form this one does not read"
	case ErrWrongPassphrase:
		return "setup: wrong passphrase"
	case ErrUnavailable:
		return "setup: unavailable on this device"
	case ErrHandshakeFailed:
		return "setup: the other device does not hold this code"
	case ErrStopped:
		return "setup: the other device stopped"
	case ErrTimedOut:
		return "setup: the other device did not answer in time"
	case ErrConnectionLost:
		return "setup: the connection was lost"
	case ErrWeakPassphrase:
		return "setup: the passphrase is too easy to guess"
	}
	return "setup: failed"
}
