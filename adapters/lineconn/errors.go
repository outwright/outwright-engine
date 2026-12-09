// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package lineconn

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
)

// Why a connection failed. No error carries a credential or the data that was sent.
var (
	ErrPlainRefused = errors.New("lineconn: a plain connection goes only to this computer")
	ErrTimeout      = errors.New("lineconn: the server did not answer in time")
	ErrClosed       = errors.New("lineconn: the connection is closed")
	ErrLineTooLong  = errors.New("lineconn: a line too long")
	// ErrDataBeforeCompress is a server that sent, after its COMPRESS answer, bytes that are no
	// compressed stream: what was sent before compression began, never inflated.
	ErrDataBeforeCompress = errors.New("lineconn: data arrived before compression began")
	// ErrDataBeforeTLS is a server that sent more after its STARTTLS answer, before the
	// handshake: what an attacker in the middle does to inject a reply.
	ErrDataBeforeTLS = errors.New("lineconn: data arrived before TLS")
)

// translate maps what the system reported to the errors above, or wraps it. A compressed stream
// cut short ends with io.ErrUnexpectedEOF: the connection closed, as an EOF is.
func translate(err error) error {
	var ne net.Error
	switch {
	case err == nil:
		return nil
	case errors.Is(err, os.ErrDeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return ErrTimeout
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed), errors.Is(err, io.ErrClosedPipe):
		return ErrClosed
	}
	return fmt.Errorf("lineconn: %w", err)
}
