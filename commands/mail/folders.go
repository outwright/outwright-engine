// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// The folder commands' refusals, before anything is queued.
const (
	// CodeInvalidName: a name a folder can't have (empty, holding the delimiter or a control
	// character), or a sibling's.
	CodeInvalidName = "invalid_name"
	// CodeSpecialFolder: the Inbox or a folder the app relies on (Sent, Drafts, Trash, Junk,
	// Archive), which can't be renamed, moved or deleted.
	CodeSpecialFolder = "special_folder"
	// CodeInvalidParent: a parent the folder can't go under (itself, one of its own, or another
	// account's folder).
	CodeInvalidParent = "invalid_parent"
	// CodeFolderChanged: the folder to delete gained or lost a subfolder or mail while the owner was
	// asked; nothing was deleted, and the owner is asked again by running it again.
	CodeFolderChanged = "folder_changed"
	// CodeTooManyAlerts: alerts on for one folder more than the most an account may have.
	CodeTooManyAlerts = "too_many_alerts"
)

// folderTrusted are a folder row's fields that are ours: its name is the owner's.
var folderTrusted = []string{"id", "account", "kind", "parent", "favorite", "name", "path", "sync", "alerts"}

func folderSpecs(d Deps) []commands.Spec {
	idParam := protocol.Param{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1, Of: protocol.OfFolder, CLIName: "folder",
		Help: "The folder, by its name, such as Receipts"}
	parentParam := protocol.Param{Name: "parent", Kind: protocol.KindID, Of: protocol.OfFolder, CLIName: "under",
		Help: "The folder to put it under, by its name, such as Money; at the top when left out"}
	nameParam := protocol.Param{Name: "name", Kind: protocol.KindString, Required: true, Positional: 2, Help: "The folder's name, such as Receipts"}
	newName := nameParam
	newName.Positional, newName.Help = 1, "The new folder's name, such as Receipts"
	toName := nameParam
	toName.Help = "The folder's new name, such as Bills"
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "mail.folder_create", CLIPath: "mail folders add", Title: "Make a folder", Group: group,
				Summary: "Make a mail folder, at the top or under another folder. The server gets it with the account's other changes.",
				Class:   protocol.ClassChange,
				Params: []protocol.Param{{Name: "account", Kind: protocol.KindID, Of: protocol.OfAccount,
					Help: "The account to make it in: its address or name, such as me@example.org"}, newName, parentParam},
				Trusted: folderTrusted,
			},
			Run: d.folderCreate,
		},
		{
			Command: protocol.Command{
				Name: "mail.folder_rename", CLIPath: "mail folders rename", Title: "Rename a folder", Group: group,
				Summary: "Rename a mail folder. Its subfolders and mail go with it.",
				Class:   protocol.ClassChange, Params: []protocol.Param{idParam, toName}, Trusted: folderTrusted,
			},
			Run: d.folderRename, Accounts: d.folderAccounts,
		},
		{
			Command: protocol.Command{
				Name: "mail.folder_move", CLIPath: "mail folders move", Title: "Move a folder", Group: group,
				Summary: "Move a mail folder under another folder of its account, or to the top.",
				Class:   protocol.ClassChange, Params: []protocol.Param{idParam, parentParam}, Trusted: folderTrusted,
			},
			Run: d.folderMove, Accounts: d.folderAccounts,
		},
		{
			Command: protocol.Command{
				Name: "mail.folder_changes", Title: "List folder changes waiting", Group: group,
				Summary: "List the accounts with a folder change waiting for the server, and the folder changes the server refused that you have not seen.",
				Class:   protocol.ClassRead, Read: true, Params: []protocol.Param{{Name: "account", Kind: protocol.KindID}},
				Trusted: []string{"waiting", "id", "account", "gave_up"},
			},
			Run: d.folderChanges,
		},
		{
			Command: protocol.Command{
				Name: "mail.folder_refusal_dismiss", Title: "Dismiss a folder refusal", Group: group,
				Summary: "Forget a refused folder change you have seen.",
				Class:   protocol.ClassChange, NotForAgents: true, Params: []protocol.Param{{Name: "id", Kind: protocol.KindID, Required: true}},
				Trusted: []string{"id"},
			},
			Run: d.folderRefusalDismiss,
		},
		{
			Command: protocol.Command{
				Name: "mail.folder_delete", CLIPath: "mail folders delete", Title: "Delete a folder", Group: group,
				Summary: "Delete a mail folder with its subfolders and the mail in them, here and on the server. You are always asked first.",
				Class:   protocol.ClassDelete, Destructive: true, Params: []protocol.Param{idParam},
				Trusted: []string{"id"},
			},
			Run: d.folderDelete, Accounts: d.folderAccounts, Prepare: d.prepareFolderDelete, Confirm: confirmFolderDelete,
		},
	}
}

// FolderChangesAnswer is mail.folder_changes' answer.
type FolderChangesAnswer struct {
	// Waiting is the accounts with a folder change waiting for the server.
	Waiting []string `json:"waiting"`
	// Refused is the folder changes refused and undone that the owner has not seen, one per
	// account at most.
	Refused []FolderRefusalRow `json:"refused"`
}

// FolderRefusalRow is a refused folder change: its id (what mail.folder_refusal_dismiss takes),
// its account, the folder's name as the change gave it, and whether it never reached the server.
type FolderRefusalRow struct {
	ID      string `json:"id"`
	Account string `json:"account"`
	Name    string `json:"name"`
	GaveUp  bool   `json:"gave_up,omitempty"`
}

// refusalPrefix starts a folder refusal's id on the wire.
const refusalPrefix = "r"

func refusalOf(text string) (int64, error) {
	rest, ok := strings.CutPrefix(text, refusalPrefix)
	n, err := strconv.ParseInt(rest, 10, 64)
	if !ok || err != nil || n <= 0 || strconv.FormatInt(n, 10) != rest {
		return 0, commands.Fail(protocol.CodeResolveFailed, "%q is not a refused folder change", text)
	}
	return n, nil
}

func (d Deps) folderChanges(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	waiting, refused, err := d.Mail.FolderChanges(ctx, model.AccountID(req.Params["account"]))
	if err != nil {
		return commands.Result{}, failure(err)
	}
	out := FolderChangesAnswer{Waiting: make([]string, 0, len(waiting)), Refused: make([]FolderRefusalRow, 0, len(refused))}
	for _, a := range waiting {
		out.Waiting = append(out.Waiting, string(a))
	}
	for _, r := range refused {
		out.Refused = append(out.Refused, FolderRefusalRow{ID: refusalPrefix + strconv.FormatInt(r.Change, 10),
			Account: string(r.Account), Name: r.Name, GaveUp: r.GaveUp})
	}
	return commands.Result{Payload: out,
		Answer: noun(len(waiting), "account") + " with a folder change waiting; " + noun(len(refused), "refusal") + " not seen yet."}, nil
}

func (d Deps) folderRefusalDismiss(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := refusalOf(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	switch err := d.Mail.DismissFolderRefusal(ctx, id); {
	case errors.Is(err, mailservice.ErrNoSuchRefusal):
		return commands.Result{}, commands.Fail(protocol.CodeNotFound, "there is no such refused folder change left to dismiss")
	case err != nil:
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: map[string]string{"id": req.Params["id"]}, Answer: "Dismissed."}, nil
}

// folderOf is the folder an id param names.
func folderOf(text string) (model.FolderID, error) {
	id, err := model.ParseFolderID(text)
	if err != nil {
		return 0, commands.Fail(protocol.CodeResolveFailed, "%q is not a folder; the list of folders shows them", text)
	}
	return id, nil
}

// optionalFolder is the folder a param names, nil when it names none.
func optionalFolder(text string) (*model.FolderID, error) {
	if text == "" {
		return nil, nil
	}
	id, err := folderOf(text)
	return &id, err
}

func (d Deps) folderAccounts(ctx context.Context, req commands.Request) ([]model.AccountID, error) {
	id, err := folderOf(req.Params["id"])
	if err != nil {
		return nil, err
	}
	f, err := d.Mail.Folder(ctx, id)
	if err != nil {
		return nil, folderFailure(err)
	}
	return []model.AccountID{f.Account}, nil
}

func (d Deps) folderCreate(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	parent, err := optionalFolder(req.Params["parent"])
	if err != nil {
		return commands.Result{}, err
	}
	f, err := d.Mail.CreateFolder(ctx, model.AccountID(req.Params["account"]), req.Params["name"], parent)
	if err != nil {
		return commands.Result{}, folderFailure(err)
	}
	return d.folderAnswer(ctx, f, "Made the folder. The server gets it with the account's other changes.")
}

func (d Deps) folderRename(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := folderOf(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	tell := d.tellsAlerts(ctx, id)
	f, err := d.Mail.RenameFolder(ctx, id, req.Params["name"])
	if err != nil {
		return commands.Result{}, folderFailure(err)
	}
	tell()
	return d.folderAnswer(ctx, f, "Renamed the folder.")
}

func (d Deps) folderMove(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := folderOf(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	parent, err := optionalFolder(req.Params["parent"])
	if err != nil {
		return commands.Result{}, err
	}
	tell := d.tellsAlerts(ctx, id)
	f, err := d.Mail.MoveFolder(ctx, id, parent)
	if err != nil {
		return commands.Result{}, folderFailure(err)
	}
	tell()
	return d.folderAnswer(ctx, f, "Moved the folder.")
}

func (d Deps) folderDelete(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := folderOf(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	// The owner said yes to what they were asked about: the same folders and mail, or nothing.
	if asked, ok := req.Prepared.(folderDeletion); ok {
		asking, cancel := context.WithTimeout(ctx, confirmTime)
		now, err := d.Mail.FolderDeletion(asking, id)
		cancel()
		if err != nil {
			return commands.Result{}, folderFailure(err)
		}
		if !now.Same(asked.takes) {
			return commands.Result{}, commands.Fail(CodeFolderChanged, "the folder changed while you were asked, so nothing was deleted; run it again to be asked anew")
		}
	}
	tell := d.tellsAlerts(ctx, id)
	if err := d.Mail.DeleteFolder(ctx, id); err != nil {
		return commands.Result{}, folderFailure(err)
	}
	tell()
	return commands.Result{Payload: map[string]string{"id": id.Wire()},
		Answer: "Deleted the folder and the mail in it. The server follows with the account's other changes."}, nil
}

// folderDeletion is what deleting a folder is about: its name, and the messages the server holds
// in it and under it, when it could be asked. Its MustAsk has the gate always ask the owner.
type folderDeletion struct {
	name, path string
	account    model.AccountID
	takes      mailservice.Deletion
}

func (folderDeletion) MustAsk() bool { return true }

func (d Deps) prepareFolderDelete(ctx context.Context, req commands.Request) (any, error) {
	id, err := folderOf(req.Params["id"])
	if err != nil {
		return nil, err
	}
	f, err := d.Mail.Folder(ctx, id)
	if err != nil {
		return nil, folderFailure(err)
	}
	asking, cancel := context.WithTimeout(ctx, confirmTime)
	defer cancel()
	takes, err := d.Mail.FolderDeletion(asking, id)
	if err != nil {
		return nil, folderFailure(err)
	}
	return folderDeletion{name: f.Name, path: mailservice.ShownPath(f), account: f.Account, takes: takes}, nil
}

func confirmFolderDelete(req commands.Request) protocol.Ask {
	del, _ := req.Prepared.(folderDeletion)
	report := map[string]any{"folder": del.name, "path": del.path, "account": string(del.account)}
	text := fmt.Sprintf("Delete the folder %q and everything in it? This removes it from the server.", del.path)
	if del.takes.Counted {
		report["messages"] = del.takes.Server
		messages := fmt.Sprintf("the %d messages", del.takes.Server)
		if del.takes.Server == 1 {
			messages = "the message"
		}
		text = fmt.Sprintf("Delete the folder %q and %s in it and its subfolders? This removes them from the server.",
			del.path, messages)
	}
	b, _ := json.Marshal(report)
	return protocol.Ask{Text: text, Report: b}
}

// folderAnswer is the folder as mail.folders shows it.
func (d Deps) folderAnswer(ctx context.Context, f model.Folder, answer string) (commands.Result, error) {
	row, err := d.oneFolderRow(ctx, f)
	if err != nil {
		return commands.Result{}, err
	}
	return commands.Result{Payload: row, Answer: answer}, nil
}

// oneFolderRow is one folder as mail.folders shows it.
func (d Deps) oneFolderRow(ctx context.Context, f model.Folder) (FolderRow, error) {
	all, err := d.Mail.Folders(ctx, f.Account)
	if err != nil {
		return FolderRow{}, failure(err)
	}
	syncs, err := d.Mail.FolderSyncs(ctx, f.Account)
	if err != nil {
		return FolderRow{}, failure(err)
	}
	return folderRow(f, all, syncs), nil
}

// folderRow is a folder as mail.folders shows it, its parent found among all, its sync in syncs
// (the account's, read once for every folder).
func folderRow(f model.Folder, all []model.Folder, syncs map[model.FolderID]mailservice.FolderSync) FolderRow {
	row := FolderRow{ID: f.ID.Wire(), Account: string(f.Account), Name: f.Name, Path: mailservice.ShownPath(f),
		Kind: string(f.Kind), Unread: f.Unread, Favorite: f.IsFavorite}
	if p, ok := mailservice.ParentOf(f, all); ok {
		row.Parent = p.Wire()
	}
	if sync, ok := syncs[f.ID]; ok {
		row.Sync, row.Alerts = string(sync.Mode), sync.Alerts
	}
	return row
}

// syncModes are the modes mail.folder_sync takes.
var syncModes = []string{string(mailservice.ModeKept), string(mailservice.ModeOnOpen), string(mailservice.ModeNone)}

func (d Deps) folderSync(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := folderOf(req.Params["folder"])
	if err != nil {
		return commands.Result{}, err
	}
	mode := mailservice.SyncMode(req.Params["mode"])
	if mode != "" && !slices.Contains(syncModes, string(mode)) {
		return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "a folder is synced kept, on_open or none")
	}
	var alerts *bool
	if v, ok := req.Params["alerts"]; ok && v != "" {
		on := v == protocol.BoolYes
		alerts = &on
	}
	if mode == "" && alerts == nil {
		return commands.Result{}, commands.Fail(protocol.CodeInvalidInput, "say what to change: mode, alerts or both")
	}
	f, err := d.Mail.SetFolderSync(ctx, id, mode, alerts)
	if errors.Is(err, mailservice.ErrTooManyAlerts) {
		return commands.Result{}, commands.Fail(CodeTooManyAlerts, "at most %d folders besides the Inbox alert", mailservice.MaxAlertFolders)
	}
	if errors.Is(err, mailservice.ErrInboxAlwaysKept) {
		return commands.Result{}, commands.Fail(CodeSpecialFolder, "the Inbox is always kept up to date and its new mail told")
	}
	if err != nil {
		return commands.Result{}, failure(err)
	}
	if d.Push != nil && (alerts != nil || d.alerts(ctx, f)) {
		d.Push.TellAlerts(f.Account)
	}
	return d.folderAnswer(ctx, f, "The folder's sync is set.")
}

// tellsAlerts is what tells push the alerting folders after an edit of the folder (a rename, a move
// or a delete changes their paths, or takes one away): nothing unless any of the account's folders
// alerts before the edit.
func (d Deps) tellsAlerts(ctx context.Context, id model.FolderID) func() {
	if d.Push == nil {
		return func() {}
	}
	f, err := d.Mail.Folder(ctx, id)
	if err != nil {
		return func() {}
	}
	if alerting, err := d.Mail.AlertFolders(ctx, f.Account); err != nil || len(alerting) == 0 {
		return func() {}
	}
	return func() { d.Push.TellAlerts(f.Account) }
}

// alerts is whether the folder's alerts are on (false when that does not read).
func (d Deps) alerts(ctx context.Context, f model.Folder) bool {
	syncs, err := d.Mail.FolderSyncs(ctx, f.Account)
	return err == nil && syncs[f.ID].Alerts
}

// folderFailure is a folder change's refusal as its code.
func folderFailure(err error) error {
	switch {
	case errors.Is(err, mailservice.ErrFolderName), errors.Is(err, mailservice.ErrFolderTaken):
		return commands.Fail(CodeInvalidName, "a folder can't have that name there")
	case errors.Is(err, mailservice.ErrFolderProtected):
		return commands.Fail(CodeSpecialFolder, "the Inbox, Sent, Drafts, Trash, Junk and Archive can't be renamed, moved or deleted")
	case errors.Is(err, mailservice.ErrFolderParent):
		return commands.Fail(CodeInvalidParent, "the folder can't go there: not under itself, one of its own subfolders or another account's folder")
	}
	return failure(err)
}
