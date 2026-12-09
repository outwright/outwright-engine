// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package lineconn

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/wait"
)

func TestTLSWithATrustedCertificate(t *testing.T) {
	ca := fakes.NewCA(t)
	c := open(t, fakes.Listen(t, fakes.Options{TLS: ca.ServerConfig(t)}, echo), TLS, Options{RootCAs: ca.Pool()})
	_ = c.Write([]byte("hi\r\n"))
	if got, err := c.ReadLine(1<<20, time.Time{}); err != nil || string(got) != "> hi" {
		t.Fatalf("got %q %v", got, err)
	}
}

func refused(t *testing.T, l *fakes.Listener, o Options) {
	t.Helper()
	c, err := Open(context.Background(), Endpoint{Host: l.Host(), Port: l.Port(), Security: TLS}, o)
	if err == nil {
		_ = c.Close()
		t.Fatal("the connection was not refused")
	}
}

func TestTLSRefusesAnUntrustedCertificate(t *testing.T) {
	ca := fakes.NewCA(t)
	refused(t, fakes.Listen(t, fakes.Options{TLS: ca.ServerConfig(t)}, echo), Options{}) // the system's trust
}

func TestTLSRefusesAnotherHostsCertificate(t *testing.T) {
	ca := fakes.NewCA(t)
	refused(t, fakes.Listen(t, fakes.Options{TLS: ca.ServerConfig(t, "example.org")}, echo), Options{RootCAs: ca.Pool()})
}

func TestTLSRefusesAnExpiredCertificate(t *testing.T) {
	ca := fakes.NewCA(t)
	refused(t, fakes.Listen(t, fakes.Options{TLS: ca.ExpiredConfig(t)}, echo), Options{RootCAs: ca.Pool()})
}

func TestStartTLSUpgrades(t *testing.T) {
	ca := fakes.NewCA(t)
	cfg := ca.ServerConfig(t)
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		if line, _ := c.ReadLine(); line != "STARTTLS" {
			return
		}
		_ = c.WriteLine("OK")
		if c.StartTLS(cfg) == nil {
			echo(c)
		}
	})
	c := open(t, l, StartTLS, Options{RootCAs: ca.Pool()})
	_ = c.Write([]byte("STARTTLS\r\n"))
	if got, _ := c.ReadLine(1<<20, time.Time{}); string(got) != "OK" {
		t.Fatalf("got %q", got)
	}
	if err := c.StartTLS(); err != nil {
		t.Fatal(err)
	}
	_ = c.Write([]byte("hi\r\n"))
	if got, err := c.ReadLine(1<<20, time.Time{}); err != nil || string(got) != "> hi" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestStartTLSRefusesBytesThatArrivedBeforeIt(t *testing.T) {
	ca := fakes.NewCA(t)
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		_, _ = c.ReadLine()
		_ = c.Write([]byte("OK\r\nINJECTED evil\r\n")) // one write: the injection rides with the answer
		drain(c)
	})
	c := open(t, l, StartTLS, Options{RootCAs: ca.Pool()})
	_ = c.Write([]byte("STARTTLS\r\n"))
	if got, _ := c.ReadLine(1<<20, time.Now().Add(wait.Limit)); string(got) != "OK" {
		t.Fatalf("got %q", got)
	}
	if err := c.StartTLS(); !errors.Is(err, ErrDataBeforeTLS) {
		t.Fatalf("STARTTLS with bytes from before the handshake unread: %v", err)
	}
	if _, err := c.ReadLine(1<<20, time.Time{}); err == nil {
		t.Fatal("the injected line was read after a refused STARTTLS")
	}
}
