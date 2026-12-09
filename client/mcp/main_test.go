// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/protocol"
)

// helperEnv makes the test binary a stand-in for outwright mcp (TestARealExecTakesTheSessionOver):
// it serves a fake daemon, never a real one, and moves to its replaced executable as Serve does.
const helperEnv = "OUTWRIGHT_MCP_TEST_HELPER"

// carriedSecret is what a client sends in a call carried over to a new process.
const carriedSecret = "carried-secret-7f3a91"

func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) == "1" {
		os.Exit(helperMain())
	}
	os.Exit(m.Run())
}

func helperMain() int {
	environ := os.Environ() // as the process was started
	res := takeResume(os.Stdin)
	resumed := res != nil
	commands := []string{"about"}
	if resumed {
		commands = append(commands, "mail.search")
	}
	d := &fakeDaemon{catalog: catalogOf(commands...), answer: func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1",
			Answer: fmt.Sprintf("pid=%d resumed=%v leaked=%v", os.Getpid(), resumed, leaks(environ))}
	}}
	sw := ownSwitcher()
	if sw == nil {
		return 1
	}
	sw.interval, sw.settle, sw.retry, sw.retryCap = 20*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond, time.Second
	err := run(context.Background(), func(ctx context.Context) (*sdk.Server, error) {
		return newServerWith(ctx, d, passThrough(*d.catalog))
	}, os.Stdin, os.Stdout, res, sw)
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper:", err)
		return 1
	}
	return 0
}

// leaks is whether the environment holds the carried secret, as it is or base64-encoded.
func leaks(environ []string) bool {
	for _, e := range environ {
		_, v, _ := strings.Cut(e, "=")
		if strings.Contains(v, carriedSecret) {
			return true
		}
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			if b, err := enc.DecodeString(v); err == nil && strings.Contains(string(b), carriedSecret) {
				return true
			}
		}
	}
	return false
}
