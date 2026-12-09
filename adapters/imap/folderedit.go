// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/adapters/lineconn"
)

// The folder commands (RFC 9051 §6.3.4–6.3.7, 6.3.11), each on a folder's wire path as LIST gave
// it (modified UTF-7), never a display name: Create encodes a name, these never encode again.

// CreatePath creates the folder at path. A folder that already exists ([ALREADYEXISTS], RFC 5530)
// is no failure.
func (c *Client) CreatePath(ctx context.Context, path string) error {
	return c.folderCommand(ctx, "ALREADYEXISTS", word("CREATE"), mailbox(lineconn.Clean(path)))
}

// Rename renames the folder from to to; the server moves its subfolders with it.
func (c *Client) Rename(ctx context.Context, from, to string) error {
	return c.folderCommand(ctx, "", word("RENAME"), mailbox(lineconn.Clean(from)), mailbox(lineconn.Clean(to)))
}

// Delete deletes the folder and the mail in it. A folder already gone ([NONEXISTENT]) is no
// failure: another client deleted it first.
func (c *Client) Delete(ctx context.Context, path string) error {
	return c.folderCommand(ctx, "NONEXISTENT", word("DELETE"), mailbox(lineconn.Clean(path)))
}

// Subscribe adds the folder to the subscribed ones.
func (c *Client) Subscribe(ctx context.Context, path string) error {
	return c.folderCommand(ctx, "", word("SUBSCRIBE"), mailbox(lineconn.Clean(path)))
}

// Unsubscribe takes the folder off the subscribed ones.
func (c *Client) Unsubscribe(ctx context.Context, path string) error {
	return c.folderCommand(ctx, "", word("UNSUBSCRIBE"), mailbox(lineconn.Clean(path)))
}

// folderCommand runs one folder command; a NO carrying the code fine is no failure.
func (c *Client) folderCommand(ctx context.Context, fine string, parts ...argument) error {
	return c.perform(ctx, func() error {
		done, err := c.execute(parts...)
		if err != nil {
			return err
		}
		if done.status == statusOK {
			return nil
		}
		if ws := words(done.code); fine != "" && done.status == statusNo && done.hasCode && len(ws) > 0 && upper(ws[0]) == fine {
			return nil
		}
		return failure(done)
	})
}

// ListUnder is the folder at path and every folder under it (by its delimiter), as LIST names them.
func (c *Client) ListUnder(ctx context.Context, path, delimiter string) ([]Folder, error) {
	clean := lineconn.Clean(path)
	var folders []Folder
	err := c.perform(ctx, func() error {
		done, err := c.run(word("LIST"), str(""), str(clean+"*"))
		if err != nil {
			return err
		}
		for _, r := range done.untagged {
			if f, ok := folderFrom(r); ok && (f.Path == clean || delimiter != "" && strings.HasPrefix(f.Path, clean+delimiter)) {
				folders = append(folders, f)
			}
		}
		return nil
	})
	return folders, err
}

// MessageCount is how many messages the folder holds on the server (STATUS MESSAGES), without
// selecting it.
func (c *Client) MessageCount(ctx context.Context, path string) (int, error) {
	count := -1
	err := c.perform(ctx, func() error {
		done, err := c.run(word("STATUS"), mailbox(lineconn.Clean(path)), word("(MESSAGES)"))
		if err != nil {
			return err
		}
		for _, r := range done.untagged {
			if n, ok := statusMessages(r); ok {
				count = n
			}
		}
		if count < 0 {
			return ErrProtocolViolation
		}
		return nil
	})
	return max(count, 0), err
}

// statusMessages is the MESSAGES of a STATUS answer.
func statusMessages(r response) (int, bool) {
	if r.kind != respData || r.keyword != "STATUS" || len(r.values) != 2 || r.values[1].kind != kindList {
		return 0, false
	}
	items := r.values[1].list
	for i := 0; i+1 < len(items); i += 2 {
		name, _ := items[i].text()
		if strings.ToUpper(name) != "MESSAGES" {
			continue
		}
		text, _ := items[i+1].text()
		n, err := strconv.ParseUint(text, 10, 31)
		if err != nil {
			return 0, false
		}
		return int(n), true
	}
	return 0, false
}
