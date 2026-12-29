// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// What the commands read through the coordinator: accounts, folders, messages, threads, lists and
// searches by an account's or a folder's name.

// opened is c's Open of id, which must answer within a few seconds.
func openedSoon(t *testing.T, c *Coordinator, id model.MessageID) Opened {
	t.Helper()
	type result struct {
		o   Opened
		err error
	}
	done := make(chan result, 1)
	go func() {
		o, err := c.Open(ctx(), id)
		done <- result{o, err}
	}()
	r := wait.Recv(t, "the open, which waited for the whole message", done)
	must(t, r.err)
	return r.o
}

// SyncState is the account's sync state as last told (protocol.md's sync states) and how many
// of its changes wait to reach its server; state is "" before anything was told.
func (c *Coordinator) SyncState(ctx context.Context, id model.AccountID) (state string, pending int, err error) {
	pending, err = c.cfg.Store.PendingCount(ctx, id)
	if err != nil {
		return "", 0, storeErr(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.told[id].state, pending, nil
}

// sameFiles fails the test unless every file mail.files lists for id (Files) is the one
// mail.attachment answers at its index, and Open lists them at the same indexes.
func sameFiles(t *testing.T, c *Coordinator, id model.MessageID) []Part {
	t.Helper()
	row, err := c.cfg.Store.Message(ctx(), id)
	must(t, err)
	files, err := c.Files(ctx(), row)
	must(t, err)
	if len(files) == 0 {
		t.Fatal("no files listed")
	}
	for i, f := range files {
		part, data, err := c.Attachment(ctx(), id, i)
		if err != nil {
			t.Errorf("file %d (%s): %v", i, f.Name, err)
			continue
		}
		// A part its sync listed with no name is named as reading it names one.
		if f.Name != "" && part.Name != f.Name || part.Type != f.Type || part.Size != len(data) {
			t.Errorf("file %d is %s (%s) in the list, %s (%s) fetched", i, f.Name, f.Type, part.Name, part.Type)
		}
	}
	o, err := c.Open(ctx(), id)
	must(t, err)
	for i, f := range files {
		if i >= len(o.Parts) || o.Parts[i].Type != f.Type || f.Name != "" && o.Parts[i].Name != f.Name {
			t.Errorf("file %d is %s in the list, not at that index when opened: %+v", i, f.Name, o.Parts)
		}
	}
	return files
}

// prefixSeeds are FuzzPrefix's seeds, run as unit cases by TestPrefixSeeds.
func prefixSeeds(_ testing.TB, add func(html string, n int)) {
	add("<p>Hello <b>there</b></p>", 5)
	add("<div style=\"display:none\">hidden</div>ä<", 1)
	add("\xff\xfe<", 0)
}

func checkPrefix(t *testing.T, html string, n int) {
	cut := prefix(html, max(n, 0))
	if len(cut) > max(n, 0) || !strings.HasPrefix(html, cut) {
		t.Fatalf("prefix %q of %q at %d", cut, html, n)
	}
}
