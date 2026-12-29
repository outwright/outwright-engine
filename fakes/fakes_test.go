// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fakes

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"image"
	"image/png"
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

// TestTheTestSupport is the fakes' shared parts used the way a test uses them: a line server
// that is plain, TLS or upgraded, the CA behind it, and the synthetic data.
func TestTheTestSupport(t *testing.T) {
	ca := NewCA(t)
	trusting := &tls.Config{RootCAs: ca.Pool(), ServerName: "127.0.0.1"}

	if !t.Run("a plain listener answers a line", func(t *testing.T) {
		l := Listen(t, Options{}, echo)
		nc, err := net.Dial("tcp", addr(l))
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		_, _ = nc.Write([]byte("hello\r\n"))
		if got, err := bufio.NewReader(nc).ReadString('\n'); err != nil || got != "echo hello\r\n" {
			t.Fatalf("got %q %v", got, err)
		}
	}) {
		return
	}

	if !t.Run("a TLS listener is trusted only through its CA, and an expired leaf is refused", func(t *testing.T) {
		l := Listen(t, Options{TLS: ca.ServerConfig(t)}, echo)
		c, err := tls.Dial("tcp", addr(l), trusting)
		if err != nil {
			t.Fatalf("with the test CA: %v", err)
		}
		_ = c.Close()
		if c, err := tls.Dial("tcp", addr(l), &tls.Config{ServerName: "127.0.0.1"}); err == nil {
			_ = c.Close()
			t.Fatal("the system trusted the test CA")
		}
		expired := Listen(t, Options{TLS: ca.ExpiredConfig(t)}, echo)
		if c, err := tls.Dial("tcp", addr(expired), trusting); err == nil {
			_ = c.Close()
			t.Fatal("an expired leaf was accepted")
		}
	}) {
		return
	}

	if !t.Run("a connection upgrades in place on STARTTLS", func(t *testing.T) {
		cfg := ca.ServerConfig(t)
		l := Listen(t, Options{}, func(c *Conn) {
			if line, _ := c.ReadLine(); line != "STARTTLS" {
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
		if got, _ := bufio.NewReader(nc).ReadString('\n'); !strings.HasPrefix(got, "OK") {
			t.Fatalf("got %q", got)
		}
		tc := tls.Client(nc, trusting)
		if err := tc.Handshake(); err != nil {
			t.Fatal(err)
		}
		_, _ = tc.Write([]byte("secret\r\n"))
		if got, err := bufio.NewReader(tc).ReadString('\n'); err != nil || got != "echo secret\r\n" {
			t.Fatalf("got %q %v", got, err)
		}
	}) {
		return
	}

	t.Run("the synthetic picture decodes at its size and the feed is one calendar", func(t *testing.T) {
		for _, size := range [][2]int{{1, 1}, {3, 2}, {70_000, 1}} {
			img, err := png.Decode(bytes.NewReader(PNG(size[0], size[1])))
			if err != nil || img.Bounds() != image.Rect(0, 0, size[0], size[1]) {
				t.Fatalf("%v: %v %v", size, img, err)
			}
		}
		text := string(WorkFeed())
		if !strings.HasPrefix(text, "BEGIN:VCALENDAR\r\n") || !strings.HasSuffix(text, "END:VCALENDAR\r\n") || strings.Count(text, "BEGIN:VEVENT") != 5 {
			t.Errorf("%q", text)
		}
		if n := strings.Count(string(ManyFeed(3)), "BEGIN:VEVENT"); n != 3 {
			t.Errorf("%d events", n)
		}
	})
}
