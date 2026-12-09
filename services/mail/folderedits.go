// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// The owner's folder changes, for the commands: made in the store at once and queued for the
// server (store.CreateFolder and the others), told to the clients, and the queue kicked.

// The folder changes' refusals, as the store says them.
var (
	ErrFolderName      = store.ErrFolderName
	ErrFolderTaken     = store.ErrFolderTaken
	ErrFolderProtected = store.ErrFolderProtected
	ErrFolderParent    = store.ErrFolderParent
)

// CreateFolder makes a folder named name under parent (nil: the top of the account's folders).
func (c *Coordinator) CreateFolder(ctx context.Context, account model.AccountID, name string, parent *model.FolderID) (model.Folder, error) {
	ctx = ownersOwn(ctx)
	prefix, err := c.madePrefix(ctx, account)
	if err != nil {
		return model.Folder{}, err
	}
	wire, err := c.wireName(ctx, account, name)
	if err != nil {
		return model.Folder{}, err
	}
	made, err := c.cfg.Store.CreateFolder(ctx, account, name, wire, parent, prefix)
	if err != nil {
		return model.Folder{}, folderErr(err)
	}
	c.foldersChanged(account, []model.FolderID{made.ID}, nil, nil)
	return made, nil
}

// RenameFolder gives the folder a new name, under the same parent.
func (c *Coordinator) RenameFolder(ctx context.Context, id model.FolderID, name string) (model.Folder, error) {
	ctx = ownersOwn(ctx)
	f, parent, err := c.withParent(ctx, id)
	if err != nil {
		return model.Folder{}, err
	}
	wire, err := c.wireName(ctx, f.Account, name)
	if err != nil {
		return model.Folder{}, err
	}
	return c.repath(ctx, f, name, wire, parent)
}

// MoveFolder moves the folder under parent (nil: the top), keeping its name.
func (c *Coordinator) MoveFolder(ctx context.Context, id model.FolderID, parent *model.FolderID) (model.Folder, error) {
	ctx = ownersOwn(ctx)
	f, _, err := c.withParent(ctx, id)
	if err != nil {
		return model.Folder{}, err
	}
	return c.repath(ctx, f, f.Name, lastPart(f.Path, f.Delimiter), parent)
}

func (c *Coordinator) repath(ctx context.Context, f model.Folder, name, wire string, parent *model.FolderID) (model.Folder, error) {
	prefix, err := c.madePrefix(ctx, f.Account)
	if err != nil {
		return model.Folder{}, err
	}
	before, err := c.cfg.Store.Folders(ctx, f.Account)
	if err != nil {
		return model.Folder{}, storeErr(err)
	}
	done, err := c.cfg.Store.RenameFolder(ctx, f.ID, name, wire, parent, prefix)
	if err != nil {
		return model.Folder{}, folderErr(err)
	}
	// The folder and every folder under it took new paths.
	var changed []model.FolderID
	for _, b := range before {
		if _, under := remainder(b.Path, f.Path, f.Delimiter); under {
			changed = append(changed, b.ID)
		}
	}
	c.foldersChanged(f.Account, nil, changed, nil)
	return done, nil
}

// DeleteFolder deletes the folder, its subfolders and the mail in them, here and on the server.
func (c *Coordinator) DeleteFolder(ctx context.Context, id model.FolderID) error {
	ctx = ownersOwn(ctx)
	f, err := c.cfg.Store.Folder(ctx, id)
	if err != nil {
		return folderErr(err)
	}
	before, err := c.cfg.Store.Folders(ctx, f.Account)
	if err != nil {
		return storeErr(err)
	}
	if err := c.cfg.Store.DeleteFolder(ctx, id); err != nil {
		return folderErr(err)
	}
	var removed []model.FolderID
	for _, b := range before {
		if _, under := remainder(b.Path, f.Path, f.Delimiter); under {
			removed = append(removed, b.ID)
		}
	}
	c.foldersChanged(f.Account, nil, nil, removed)
	return nil
}

// FolderRefusal is a folder change the server refused, or that was given up, and was undone,
// kept until the owner has seen it.
type FolderRefusal = store.FolderRefusal

// FolderChanges is the accounts ("": every account, else only that one) with a folder change
// waiting for the server, and the refusals the owner has not seen.
func (c *Coordinator) FolderChanges(ctx context.Context, account model.AccountID) ([]model.AccountID, []FolderRefusal, error) {
	waiting, err := c.cfg.Store.FolderChangesWaiting(ctx, account)
	if err != nil {
		return nil, nil, storeErr(err)
	}
	refused, err := c.cfg.Store.FolderRefusals(ctx, account)
	return waiting, refused, storeErr(err)
}

// ErrNoSuchRefusal is a refusal not kept: seen already, or a newer one took its place.
var ErrNoSuchRefusal = errors.New("mail: no such folder refusal")

// DismissFolderRefusal forgets the refusal of the change, which the owner has seen.
func (c *Coordinator) DismissFolderRefusal(ctx context.Context, change int64) error {
	ctx = ownersOwn(ctx)
	gone, err := c.cfg.Store.DismissFolderRefusal(ctx, change)
	if err != nil {
		return storeErr(err)
	}
	if !gone {
		return ErrNoSuchRefusal
	}
	return nil
}

// Deletion is what deleting a folder takes, as the owner is asked about it: the folder and every
// folder under it (ids and paths, in path order), the messages held here in them, and, when the
// server could be asked, the messages it holds in them.
type Deletion struct {
	Folders []model.FolderPath
	Held    int
	Server  int
	Counted bool
}

// Same is whether d takes what other does: the same folders, as much mail here, and on the server
// as much as other counted (a count now unknown is no match).
func (d Deletion) Same(other Deletion) bool {
	same := slices.EqualFunc(d.Folders, other.Folders, func(a, b model.FolderPath) bool { return a.ID == b.ID && a.Path == b.Path }) &&
		d.Held == other.Held
	if other.Counted {
		same = same && d.Counted && d.Server == other.Server
	}
	return same
}

// FolderDeletion is what deleting the folder would take now.
func (c *Coordinator) FolderDeletion(ctx context.Context, id model.FolderID) (Deletion, error) {
	f, err := c.cfg.Store.Folder(ctx, id)
	if err != nil {
		return Deletion{}, folderErr(err)
	}
	all, err := c.cfg.Store.Folders(ctx, f.Account)
	if err != nil {
		return Deletion{}, storeErr(err)
	}
	var d Deletion
	var ids []model.FolderID
	for _, o := range all {
		if _, under := remainder(o.Path, f.Path, f.Delimiter); under {
			d.Folders = append(d.Folders, model.FolderPath{ID: o.ID, Path: o.Path})
			ids = append(ids, o.ID)
		}
	}
	slices.SortFunc(d.Folders, func(a, b model.FolderPath) int { return strings.Compare(a.Path, b.Path) })
	if d.Held, err = c.cfg.Store.HeldIn(ctx, ids); err != nil {
		return Deletion{}, storeErr(err)
	}
	d.Server, d.Counted = c.FolderMessages(ctx, id)
	return d, nil
}

// FolderMessages is how many messages the folder and every folder under it hold on the server
// (STATUS), for the owner asked to delete it; false when the server can't be asked now.
func (c *Coordinator) FolderMessages(ctx context.Context, id model.FolderID) (int, bool) {
	f, err := c.cfg.Store.Folder(ctx, id)
	if err != nil {
		return 0, false
	}
	s, ok := c.current(ctx)[f.Account]
	if !ok {
		return 0, false
	}
	n, err := s.MessagesUnder(ctx, f.Path, f.Delimiter)
	return n, err == nil
}

// ShownPath is a folder's path as the owner reads it: each part decoded (modified UTF-7).
func ShownPath(f model.Folder) string {
	if f.Delimiter == "" {
		return decodedPart(f.Path)
	}
	parts := strings.Split(f.Path, f.Delimiter)
	for i, p := range parts {
		parts[i] = decodedPart(p)
	}
	return strings.Join(parts, f.Delimiter)
}

// ParentOf is the folder f is directly under among all, when there is one.
func ParentOf(f model.Folder, all []model.Folder) (model.FolderID, bool) {
	if f.Delimiter == "" {
		return 0, false
	}
	i := strings.LastIndex(f.Path, f.Delimiter)
	if i <= 0 {
		return 0, false
	}
	above := f.Path[:i]
	j := slices.IndexFunc(all, func(o model.Folder) bool { return o.Path == above })
	if j < 0 {
		return 0, false
	}
	return all[j].ID, true
}

// withParent is the folder and the folder it is under (nil at the top).
func (c *Coordinator) withParent(ctx context.Context, id model.FolderID) (model.Folder, *model.FolderID, error) {
	f, err := c.cfg.Store.Folder(ctx, id)
	if err != nil {
		return model.Folder{}, nil, folderErr(err)
	}
	all, err := c.cfg.Store.Folders(ctx, f.Account)
	if err != nil {
		return model.Folder{}, nil, storeErr(err)
	}
	if p, ok := ParentOf(f, all); ok {
		return f, &p, nil
	}
	return f, nil, nil
}

// madePrefix is where a top folder goes: where the account's last folder sync found the server
// keeps them (its personal namespace); before any, under the Inbox (with its delimiter) when every
// other folder of the account is, as on servers that refuse folders anywhere else; else the top.
func (c *Coordinator) madePrefix(ctx context.Context, account model.AccountID) (string, error) {
	held, ok, err := c.cfg.Store.AccountSetting(ctx, account, store.SettingFolderPrefix)
	if err != nil {
		return "", storeErr(err)
	}
	var prefix string
	if ok && json.Unmarshal([]byte(held), &prefix) == nil {
		return prefix, nil
	}
	folders, err := c.cfg.Store.Folders(ctx, account)
	if err != nil {
		return "", storeErr(err)
	}
	i := slices.IndexFunc(folders, func(f model.Folder) bool { return f.Kind == model.FolderInbox })
	if i < 0 || folders[i].Delimiter == "" {
		return "", nil
	}
	prefix = "INBOX" + folders[i].Delimiter
	others := 0
	for _, f := range folders {
		if f.Kind == model.FolderInbox || f.UIDValidity == 0 {
			continue
		}
		others++
		if !strings.HasPrefix(strings.ToUpper(f.Path), strings.ToUpper(prefix)) {
			return "", nil
		}
	}
	if others == 0 {
		return "", nil
	}
	return prefix, nil
}

func (c *Coordinator) foldersChanged(account model.AccountID, added, changed, removed []model.FolderID) {
	if c.cfg.Events != nil {
		c.cfg.Events.Folders(account, added, changed, removed)
	}
	c.Changed(account)
}

// wireName is the name as the server writes it: trimmed, cleaned, modified UTF-7.
func wireName(name string) string { return imap.EncodeUTF7(lineconn.Clean(strings.TrimSpace(name))) }

// wireName is the name as the account's mail protocol writes it in a path: over Graph a
// segment with any "/" escaped (Graph allows one in a name), else as an IMAP server writes it,
// where its delimiter in a name is refused.
func (c *Coordinator) wireName(ctx context.Context, account model.AccountID, name string) (string, error) {
	a, err := c.cfg.Store.Account(ctx, account)
	if err != nil {
		return "", storeErr(err)
	}
	if a.MailVia == model.MailViaGraph || a.MailVia == model.MailViaJMAP {
		// A Graph folder's and a JMAP mailbox's path is its names joined (graphSegment each).
		return graphSegment(lineconn.Clean(strings.TrimSpace(name))), nil
	}
	return wireName(name), nil
}

func lastPart(path, delimiter string) string {
	if i := strings.LastIndex(path, delimiter); delimiter != "" && i >= 0 {
		return path[i+len(delimiter):]
	}
	return path
}

func decodedPart(p string) string {
	if name, ok := imap.DecodeUTF7(p); ok {
		return name
	}
	return p
}

// folderErr is a store refusal as it is, any other failure the service's.
func folderErr(err error) error {
	for _, e := range []error{ErrFolderName, ErrFolderTaken, ErrFolderProtected, ErrFolderParent, ErrNoSuchFolder} {
		if errors.Is(err, e) {
			return e
		}
	}
	return storeErr(err)
}

// MessagesUnder is how many messages the server holds in the folder at path and every selectable
// folder under it (STATUS MESSAGES each).
func (s *Syncer) MessagesUnder(ctx context.Context, path, delimiter string) (int, error) {
	total := 0
	err := s.inTurn(ctx, RoleQueue, func(ctx context.Context, c *imap.Client) error {
		under, err := c.ListUnder(ctx, path, delimiter)
		if err != nil {
			return imapErr(err)
		}
		for _, f := range under {
			if !f.Selectable {
				continue
			}
			n, err := c.MessageCount(ctx, f.Path)
			if err != nil {
				return imapErr(err)
			}
			total += n
		}
		return nil
	})
	return total, err
}
