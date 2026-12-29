// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/store"
	"github.com/outwright/outwright-engine/transport"
)

// stallingDriver is SQLite's driver whose next read, once armed, is held in SQLite itself: the
// store's query runs a count that never ends, on the store's own context, until SQLite is
// interrupted by that context's end. What ended it is told on ended.
const stallingDriver = "sqlite-stalling"

var (
	registerStalling sync.Once
	stallArmed       atomic.Bool
	stallEntered     = make(chan struct{}, 1)
	stallEnded       = make(chan error, 1)
)

type stallDriver struct{ inner driver.Driver }

func (d stallDriver) Open(name string) (driver.Conn, error) {
	c, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return stallConn{recordingConn{Conn: c, rec: recorderOf(name)}}, nil
}

// stallConn is recordingConn (every call passed to SQLite's connection) with the armed read held.
type stallConn struct{ recordingConn }

func (c stallConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "SELECT") || !stallArmed.CompareAndSwap(true, false) {
		return q.QueryContext(ctx, query, args)
	}
	stallEntered <- struct{}{}
	rows, err := q.QueryContext(ctx, `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c) SELECT count(*) FROM c`, nil)
	if err == nil {
		dest := make([]driver.Value, 1)
		for err == nil {
			err = rows.Next(dest)
		}
		_ = rows.Close()
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	stallEnded <- err
	return nil, err
}

// cancelClient is the protocol's client side for this test: it takes events and answers nothing.
type cancelClient struct{}

func (cancelClient) SessionUpdate(context.Context, acp.SessionNotification) error { return nil }
func (cancelClient) RequestPermission(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
}
func (cancelClient) ReadTextFile(context.Context, acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, nil
}
func (cancelClient) WriteTextFile(context.Context, acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, nil
}
func (cancelClient) CreateTerminal(context.Context, acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, nil
}
func (cancelClient) KillTerminal(context.Context, acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, nil
}
func (cancelClient) TerminalOutput(context.Context, acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, nil
}
func (cancelClient) ReleaseTerminal(context.Context, acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, nil
}
func (cancelClient) WaitForTerminalExit(context.Context, acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, nil
}

// cancelStopsARead: a read the client cancels by its session stops in the engine, inside the store:
// the store's query, held in SQLite, is interrupted with context.Canceled, through the transport,
// the command and the store.
func cancelStopsARead(t *testing.T) {
	registerStalling.Do(func() {
		db, err := sql.Open("sqlite", "file::memory:")
		if err != nil {
			t.Fatal(err)
		}
		inner := db.Driver()
		_ = db.Close()
		sql.Register(stallingDriver, stallDriver{inner: inner})
	})
	path := filepath.Join(t.TempDir(), "outwright.db")
	made, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = made.Close()
	h := openHarness(t, path, stallingDriver)
	ctx := t.Context()
	nc, err := transport.Pipe(ctx, transport.Config{Home: filepath.Join(t.TempDir(), "home"), Version: "0.1.0", Plan: "open",
		Registry: h.registry, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nc.Close() })
	conn := acp.NewClientSideConnection(cancelClient{}, nc, io.Reader(nc))
	conn.SetLogger(slog.New(slog.DiscardHandler))
	if _, err := conn.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber}); err != nil {
		t.Fatal(err)
	}
	sess, err := conn.NewSession(ctx, acp.NewSessionRequest{Cwd: "/", McpServers: []acp.McpServer{}})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := json.Marshal(protocol.CommandRequest{Command: "mail.list"})
	stallArmed.Store(true)
	t.Cleanup(func() { stallArmed.Store(false) })
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		_, _ = conn.Prompt(context.Background(), acp.PromptRequest{SessionId: sess.SessionId,
			Prompt: []acp.ContentBlock{acp.TextBlock(string(req))}})
	}()
	wait.Recv(t, "the read to reach the store", stallEntered)
	if err := conn.Cancel(ctx, acp.CancelNotification{SessionId: sess.SessionId}); err != nil {
		t.Fatal(err)
	}
	if err := wait.Recv(t, "the store's read to end at its session's cancel", stallEnded); !errors.Is(err, context.Canceled) {
		t.Fatalf("the store's read ended with %v, not cancelled", err)
	}
	wait.Recv(t, "the cancelled read's answer", answered)
}
