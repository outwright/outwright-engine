// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"

	"github.com/outwright/outwright-engine/adapters/lineconn"
)

// ListFolders is every folder LIST names.
func (c *Client) ListFolders(ctx context.Context) ([]Folder, error) {
	var folders []Folder
	err := c.perform(ctx, func() error {
		done, err := c.run(word("LIST"), str(""), str("*"))
		if err != nil {
			return err
		}
		for _, r := range done.untagged {
			if f, ok := folderFrom(r); ok {
				folders = append(folders, f)
			}
		}
		return nil
	})
	return folders, err
}

// Create creates a folder from a display name, written in modified UTF-7 (`R&D` is `R&-D`). A
// folder that already exists ([ALREADYEXISTS], RFC 5530) is no failure.
func (c *Client) Create(ctx context.Context, name string) error {
	return c.perform(ctx, func() error {
		done, err := c.execute(word("CREATE"), mailbox(EncodeUTF7(lineconn.Clean(name))))
		if err != nil {
			return err
		}
		if done.status == statusOK {
			return nil
		}
		if ws := words(done.code); done.status == statusNo && done.hasCode && len(ws) > 0 && upper(ws[0]) == "ALREADYEXISTS" {
			return nil
		}
		return failure(done)
	})
}

// PersonalNamespace is the prefix and delimiter of the owner's own folders (RFC 2342), asked
// once per connection; nil when the server does not offer NAMESPACE or names no usable personal
// namespace.
func (c *Client) PersonalNamespace(ctx context.Context) (*Namespace, error) {
	c.mu.Lock()
	answer := c.namespace
	c.mu.Unlock()
	if answer != nil {
		return answer.value, nil
	}
	if !c.has("NAMESPACE") {
		return nil, nil
	}
	var found *Namespace
	err := c.perform(ctx, func() error {
		// A server that offers NAMESPACE and then refuses it has said nothing.
		done, err := c.execute(word("NAMESPACE"))
		if err != nil || done.status != statusOK {
			return err
		}
		for _, r := range done.untagged {
			if ns, ok := namespaceFrom(r); ok {
				found = &ns
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.namespace = &namespaceAnswer{value: found}
	c.mu.Unlock()
	return found, nil
}
