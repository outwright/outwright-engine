// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package lineconn

import (
	"net"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// readLineSeeds are FuzzReadLine's seeds, run as unit cases by TestReadLineSeeds.
func readLineSeeds(_ testing.TB, add func(data []byte, max int)) {
	add([]byte("a\r\nb\nc"), 4)
	add([]byte("\r\r\n\n"), 0)
	add(make([]byte, 5000), 1000)
}

func TestReadLineSeeds(t *testing.T) {
	readLineSeeds(t, func(data []byte, max int) { checkReadLine(t, data, max) })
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
