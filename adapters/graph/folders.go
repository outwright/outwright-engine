// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
)

// The folder tree: listed, the well-known folders, made, renamed, moved and deleted.

// MailFolders is every mail folder, child folders walked (at most maxMailFolders, maxFolderDepth
// deep), each well-known folder named.
func (c *Client) MailFolders(ctx context.Context) ([]MailFolder, error) {
	type level struct {
		path  string
		depth int
	}
	queue := []level{{"me/mailFolders", 0}}
	seen := map[string]bool{}
	var found []MailFolder
	for len(queue) > 0 && len(found) < c.limits().Folders {
		next := queue[0]
		queue = queue[1:]
		first, err := c.url(next.path, param{"$select", "id,displayName,parentFolderId,childFolderCount"},
			param{"$top", strconv.Itoa(mailPageSize)})
		if err != nil {
			return nil, err
		}
		pages, err := c.pages(ctx, first, preferListing)
		if err != nil {
			return nil, err
		}
		for _, page := range pages {
			folders, children, err := folderEntries(page)
			if err != nil {
				return nil, err
			}
			for i, f := range folders {
				if seen[f.ID] || len(found) >= c.limits().Folders {
					continue
				}
				seen[f.ID] = true
				if next.depth == 0 {
					f.ParentID = ""
				}
				found = append(found, f)
				if children[i] && next.depth+1 <= maxFolderDepth {
					queue = append(queue, level{"me/mailFolders/" + segment(f.ID) + "/childFolders", next.depth + 1})
				}
			}
		}
	}
	for _, name := range WellKnownFolders {
		id, ok, err := c.wellKnown(ctx, name)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		for i := range found {
			if found[i].ID == id {
				found[i].WellKnown = name
			}
		}
	}
	return found, nil
}

// wellKnown is the id of the folder Graph knows by name; false when the account has none.
func (c *Client) wellKnown(ctx context.Context, name string) (string, bool, error) {
	u, err := c.url("me/mailFolders/"+segment(name), param{"$select", "id"})
	if err != nil {
		return "", false, err
	}
	data, err := c.send(ctx, http.MethodGet, u, request{prefer: preferImmutable})
	if errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	m, ok := objectOf(data)
	if !ok {
		return "", false, fail(KindMalformed)
	}
	id, ok := idString(m["id"])
	return id, ok, nil
}

// folderEntries is the folders of one listing page, and whether each has child folders.
func folderEntries(page []byte) ([]MailFolder, []bool, error) {
	list, err := entries(page)
	if err != nil {
		return nil, nil, err
	}
	var folders []MailFolder
	var children []bool
	for _, e := range list {
		id, ok := idString(e["id"])
		if !ok {
			continue
		}
		parent, _ := idString(e["parentFolderId"])
		name, _ := e["displayName"].(string)
		count, _ := e["childFolderCount"].(float64)
		folders = append(folders, MailFolder{ID: id, ParentID: parent, DisplayName: prefix(name, maxFolderName)})
		children = append(children, count > 0)
	}
	return folders, children, nil
}

// CreateMailFolder makes a folder named name under parentID ("" for the top of the mailbox);
// hidden makes it a hidden folder (isHidden), which Graph's folder lists leave out.
func (c *Client) CreateMailFolder(ctx context.Context, parentID, name string, hidden bool) (MailFolder, error) {
	path := "me/mailFolders"
	if parentID != "" {
		path += "/" + segment(parentID) + "/childFolders"
	}
	body := map[string]any{"displayName": stripLine(name)}
	if hidden {
		body["isHidden"] = true
	}
	data, err := c.call(ctx, http.MethodPost, path, body)
	if err != nil {
		return MailFolder{}, err
	}
	return createdFolder(data, parentID)
}

// createdFolder is the folder a create answers, under parentID.
func createdFolder(data []byte, parentID string) (MailFolder, error) {
	m, ok := objectOf(data)
	if !ok {
		return MailFolder{}, fail(KindMalformed)
	}
	id, ok := idString(m["id"])
	if !ok {
		return MailFolder{}, fail(KindMalformed)
	}
	shown, _ := m["displayName"].(string)
	return MailFolder{ID: id, ParentID: parentID, DisplayName: prefix(shown, maxFolderName)}, nil
}

// RenameMailFolder renames the folder.
func (c *Client) RenameMailFolder(ctx context.Context, id, name string) error {
	_, err := c.call(ctx, http.MethodPatch, "me/mailFolders/"+segment(id), map[string]any{"displayName": stripLine(name)})
	return err
}

// MoveMailFolder moves the folder under toParentID ("" for the top of the mailbox).
func (c *Client) MoveMailFolder(ctx context.Context, id, toParentID string) error {
	if toParentID == "" {
		toParentID = "msgfolderroot"
	}
	_, err := c.call(ctx, http.MethodPost, "me/mailFolders/"+segment(id)+"/move", map[string]any{"destinationId": toParentID})
	return err
}

// DeleteMailFolder deletes the folder, and all in it, for good (a plain DELETE would only move it
// to Deleted Items).
func (c *Client) DeleteMailFolder(ctx context.Context, id string) error {
	_, err := c.call(ctx, http.MethodPost, "me/mailFolders/"+segment(id)+"/permanentDelete", nil)
	return err
}

// maxTopMessages is the most message ids TopFolderMessages takes in all.
var maxTopMessages = 1 << 17

// FolderMessages is a folder at the top of the mailbox with the ids of its messages.
type FolderMessages struct {
	ID, Name string
	Total    int
	Messages []string
}

// TopFolderMessages is the folders at the top of the mailbox, hidden ones too, whose names keep
// takes, each with its messages' ids: one listing with the ids expanded, a folder holding more
// than came with it paged until its count is reached. Every page of folders is read, so folders
// not asked for hide none that are; more than maxTopMessages ids in all is KindTooLarge, and a
// listing whose page brings nothing new ends as KindLoop.
func (c *Client) TopFolderMessages(ctx context.Context, keep func(name string) bool) ([]FolderMessages, error) {
	next, err := c.url("me/mailFolders", param{"includeHiddenFolders", "true"},
		param{"$select", "id,displayName,totalItemCount"}, param{"$expand", "messages($select=id)"},
		param{"$top", strconv.Itoa(mailPageSize)})
	if err != nil {
		return nil, err
	}
	var out []FolderMessages
	seen := map[string]bool{}
	held := 0
	for next != nil {
		data, err := c.send(ctx, http.MethodGet, next, request{prefer: preferListing})
		if err != nil {
			return nil, err
		}
		folders, link, err := folderMessagesPage(data)
		if err != nil {
			return nil, err
		}
		fresh := false
		for _, f := range folders {
			if seen[f.ID] {
				continue
			}
			seen[f.ID], fresh = true, true
			if !keep(f.Name) {
				continue
			}
			if len(f.Messages) < f.Total {
				// No further than one past what may still be taken, whatever the count told.
				if f.Messages, err = c.folderMessageIDs(ctx, f.ID, min(f.Total, maxTopMessages-held+1)); err != nil {
					return nil, err
				}
			}
			if held += len(f.Messages); held > maxTopMessages {
				return nil, fail(KindTooLarge)
			}
			out = append(out, f)
		}
		if link != nil && !fresh {
			return nil, fail(KindLoop)
		}
		next = link
	}
	return out, nil
}

// folderMessageIDs is the ids of the folder's messages, paged until total of them came or the
// listing ended.
func (c *Client) folderMessageIDs(ctx context.Context, folderID string, total int) ([]string, error) {
	next, err := c.url("me/mailFolders/"+segment(folderID)+"/messages", param{"$select", "id"},
		param{"$top", strconv.Itoa(mailPageSize)})
	if err != nil {
		return nil, err
	}
	var ids []string
	seen := map[string]bool{}
	for next != nil && len(ids) < total {
		data, err := c.send(ctx, http.MethodGet, next, request{prefer: preferListing})
		if err != nil {
			return nil, err
		}
		found, err := entries(data)
		if err != nil {
			return nil, err
		}
		before := len(ids)
		for _, id := range idsOf(found) {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		if next, err = nextLink(data); err != nil {
			return nil, err
		}
		if next != nil && len(ids) == before {
			return nil, fail(KindLoop)
		}
	}
	return ids, nil
}

// idsOf is the entries' ids, those that are none left out.
func idsOf(list []map[string]any) []string {
	var ids []string
	for _, e := range list {
		if id, ok := idString(e["id"]); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

// folderMessagesPage is one page of the folders listed with their messages' ids, and the next
// page's link, nil on the last.
func folderMessagesPage(data []byte) ([]FolderMessages, *url.URL, error) {
	list, err := entries(data)
	if err != nil {
		return nil, nil, err
	}
	link, err := nextLink(data)
	if err != nil {
		return nil, nil, err
	}
	var folders []FolderMessages
	for _, e := range list {
		id, ok := idString(e["id"])
		if !ok {
			continue
		}
		name, _ := e["displayName"].(string)
		count, _ := e["totalItemCount"].(float64)
		var messages []map[string]any
		expanded, _ := e["messages"].([]any)
		for _, m := range expanded {
			if m, ok := m.(map[string]any); ok {
				messages = append(messages, m)
			}
		}
		folders = append(folders, FolderMessages{ID: id, Name: prefix(name, maxFolderName),
			Total: int(max(0, min(count, math.MaxInt32))), Messages: idsOf(messages)})
	}
	return folders, link, nil
}

// TrashMailFolder moves the folder to Deleted Items (a plain DELETE), where DeleteMailFolder's
// permanentDelete is not served.
func (c *Client) TrashMailFolder(ctx context.Context, id string) error {
	_, err := c.call(ctx, http.MethodDelete, "me/mailFolders/"+segment(id), nil)
	return err
}
