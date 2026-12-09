// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fakes

import (
	"bufio"
	"crypto/tls"
	"net"
	"strconv"
	"strings"
	"testing"
)

func addr(l *Listener) string { return net.JoinHostPort(l.Host(), strconv.Itoa(int(l.Port()))) }

func echo(c *Conn) {
	for {
		line, err := c.ReadLine()
		if err != nil {
			return
		}
		if line == "STARTTLS" {
			continue
		}
		_ = c.WriteLine("echo " + line)
	}
}

func TestPlainEcho(t *testing.T) {
	l := Listen(t, Options{}, echo)
	nc, err := net.Dial("tcp", addr(l))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	_, _ = nc.Write([]byte("hello\r\n"))
	got, err := bufio.NewReader(nc).ReadString('\n')
	if err != nil || got != "echo hello\r\n" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestTLSListenerTrustsOnlyItsCA(t *testing.T) {
	ca := NewCA(t)
	l := Listen(t, Options{TLS: ca.ServerConfig(t)}, echo)
	c, err := tls.Dial("tcp", addr(l), &tls.Config{RootCAs: ca.Pool(), ServerName: "127.0.0.1"})
	if err != nil {
		t.Fatalf("with the test CA: %v", err)
	}
	_ = c.Close()
	if c, err := tls.Dial("tcp", addr(l), &tls.Config{ServerName: "127.0.0.1"}); err == nil {
		_ = c.Close()
		t.Fatal("the system trusted the test CA")
	}
}

func TestExpiredLeafIsRefused(t *testing.T) {
	ca := NewCA(t)
	l := Listen(t, Options{TLS: ca.ExpiredConfig(t)}, echo)
	if c, err := tls.Dial("tcp", addr(l), &tls.Config{RootCAs: ca.Pool(), ServerName: "127.0.0.1"}); err == nil {
		_ = c.Close()
		t.Fatal("an expired leaf was accepted")
	}
}

func TestStartTLSUpgrades(t *testing.T) {
	ca := NewCA(t)
	cfg := ca.ServerConfig(t)
	l := Listen(t, Options{}, func(c *Conn) {
		line, _ := c.ReadLine()
		if line != "STARTTLS" {
			return
		}
		_ = c.WriteLine("OK begin")
		if c.StartTLS(cfg) != nil {
			return
		}
		echo(c)
	})
	nc, err := net.Dial("tcp", addr(l))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	_, _ = nc.Write([]byte("STARTTLS\r\n"))
	r := bufio.NewReader(nc)
	if got, _ := r.ReadString('\n'); !strings.HasPrefix(got, "OK") {
		t.Fatalf("got %q", got)
	}
	tc := tls.Client(nc, &tls.Config{RootCAs: ca.Pool(), ServerName: "127.0.0.1"})
	if err := tc.Handshake(); err != nil {
		t.Fatal(err)
	}
	_, _ = tc.Write([]byte("secret\r\n"))
	if got, err := bufio.NewReader(tc).ReadString('\n'); err != nil || got != "echo secret\r\n" {
		t.Fatalf("got %q %v", got, err)
	}
}
