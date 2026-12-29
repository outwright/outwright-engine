// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package lineconn

import (
	"encoding/base64"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// readLineSeeds are FuzzReadLine's seeds, run as unit cases by TestReadLineSeeds.
func readLineSeeds(_ testing.TB, add func(data []byte, max int)) {
	add([]byte("a\r\nb\nc"), 4)
	add([]byte("\r\r\n\n"), 0)
	add(make([]byte, 5000), 1000)
}

func checkReadLine(t *testing.T, data []byte, max int) {
	client, server := net.Pipe()
	go func() {
		_, _ = server.Write(data)
		_ = server.Close()
	}()
	c := wrap(client, Options{Timeout: wait.Limit})
	defer c.Close()
	for range 100 {
		if _, err := c.ReadLine(max, time.Time{}); err != nil {
			return
		}
	}
}

// checkOAuthBearer: a response built is base64 of a frame with exactly five ^A and no other
// control character, so no part can add a field or end it early (FuzzOAuthBearer).
func checkOAuthBearer(t *testing.T, user, host string, port uint16, token string) {
	s, ok := OAuthBearer(user, host, port, model.NewSecret(token))
	if !ok {
		return
	}
	raw, err := base64.StdEncoding.DecodeString(s.Reveal())
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if strings.Count(text, "\x01") != 5 || !strings.HasSuffix(text, "\x01auth=Bearer "+token+"\x01\x01") ||
		strings.ContainsFunc(strings.ReplaceAll(text, "\x01", ""), isControl) {
		t.Fatalf("%q", text)
	}
}
