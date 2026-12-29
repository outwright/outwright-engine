// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package lineconn

import (
	"crypto/tls"
	"crypto/x509"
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
	// ErrCertificate is a server whose certificate does not verify for its name: not signed by a
	// trusted authority, for another name, or expired. Nothing was sent over it.
	ErrCertificate = errors.New("lineconn: the server's certificate does not verify")
	// ErrUnknownHost is a server name that does not exist (NXDOMAIN): the account's setup, never
	// the network.
	ErrUnknownHost = errors.New("lineconn: no such server")
)

// translate maps what the system reported to the errors above, or wraps it. A compressed stream
// cut short ends with io.ErrUnexpectedEOF: the connection closed, as an EOF is. A certificate
// that does not verify is ErrCertificate and a name with no such host ErrUnknownHost, each with
// the system's words.
func translate(err error) error {
	var ne net.Error
	var dns *net.DNSError
	switch {
	case err == nil:
		return nil
	case untrusted(err):
		return fmt.Errorf("%w: %v", ErrCertificate, err)
	case errors.As(err, &dns) && dns.IsNotFound:
		return fmt.Errorf("%w: %v", ErrUnknownHost, err)
	case errors.Is(err, os.ErrDeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return ErrTimeout
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed), errors.Is(err, io.ErrClosedPipe):
		return ErrClosed
	}
	return fmt.Errorf("lineconn: %w", err)
}

// SetupFault is ErrCertificate for a certificate that did not verify and ErrUnknownHost for a
// name with no such host (NXDOMAIN), as translate says them; nil for anything else. The HTTP
// adapters tell these apart from the network with it.
func SetupFault(err error) error {
	var dns *net.DNSError
	switch {
	case err == nil:
		return nil
	case untrusted(err):
		return ErrCertificate
	case errors.As(err, &dns) && dns.IsNotFound:
		return ErrUnknownHost
	}
	return nil
}

// untrusted is whether err is a certificate that did not verify.
func untrusted(err error) bool {
	var verification *tls.CertificateVerificationError
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	return errors.As(err, &verification) || errors.As(err, &authority) || errors.As(err, &hostname) ||
		errors.As(err, &invalid)
}
