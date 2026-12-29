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
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// Bounds on a change.
const (
	// maxIDs is the most ids one change takes.
	maxIDs = 500
	// askedSubjects is how many subjects a delete's question names.
	askedSubjects = 3
	// confirmTime bounds looking up the subjects a delete's question names.
	confirmTime = 5 * time.Second
)

// movableKinds are the folder kinds a move takes. Not the Trash: moving there is a delete, which
// is mail.delete's, under the owner's delete rule.
var movableKinds = []string{
	string(model.FolderInbox), string(model.FolderArchive), string(model.FolderJunk),
	string(model.FolderSent), string(model.FolderDrafts),
}

// outcomeTrusted are the fields of a change's outcomes, every one ours.
var outcomeTrusted = []string{"id", "outcome", "code"}

func idsParam() protocol.Param {
	return protocol.Param{Name: "ids", Kind: protocol.KindIDs, Required: true, Positional: 1, CLIName: "messages",
		Help: "The messages, as search or inbox shows them, such as m12 m13"}
}

// Change is the change and delete commands: mail.mark, mail.move and mail.archive (change), and
// mail.delete (delete). Each goes through the queue, here at once and on the server soon after,
// and answers each id's outcome.
func Change(d Deps) []commands.Spec {
	return append([]commands.Spec{
		{
			Command: protocol.Command{
				Name: "mail.mark", CLIPath: "mail mark", Title: "Mark messages", Group: group,
				Summary: "Mark messages read or unread, flagged or not.",
				Class:   protocol.ClassChange,
				Params: []protocol.Param{idsParam(),
					{Name: "read", Kind: protocol.KindBool, CLIOff: "unread", Help: "Mark them read, or unread"},
					{Name: "flagged", Kind: protocol.KindBool, CLIName: "flag", CLIOff: "unflag",
						Help: "Flag them, or take the flag off"}},
				Trusted: outcomeTrusted,
			},
			Run:      d.mark,
			Accounts: d.idAccounts,
		},
		{
			Command: protocol.Command{
				Name: "mail.move", CLIPath: "mail move", Title: "Move messages", Group: group,
				Summary: "Move messages to a folder. To move them to the Trash, delete them.",
				Class:   protocol.ClassChange,
				Params: []protocol.Param{idsParam(),
					// No Of: the name goes to the daemon, which looks for it in each message's own account.
					{Name: "folder", Kind: protocol.KindID, CLIName: "to",
						Help: "The folder, by its name or path, such as Receipts, in each message's own account"},
					{Name: "kind", Kind: protocol.KindString, Choices: movableKinds,
						Help: "Or the message's own account's folder of this kind, such as archive"}},
				Trusted: outcomeTrusted,
			},
			Run:      d.move,
			Accounts: d.idAccounts,
		},
		{
			Command: protocol.Command{
				Name: "mail.report", CLIPath: "mail report junk", Title: "Report junk", Group: group,
				CLIAliases: []protocol.CLIAlias{
					{Path: "mail report phishing", Params: map[string]string{"phishing": protocol.BoolYes},
						Summary: "Report messages as phishing: they go to Junk, and their server learns from it."},
					{Path: "mail report not-junk", Params: map[string]string{"notJunk": protocol.BoolYes},
						Summary: "Report messages as not junk: they go out of Junk to the Inbox, and their server learns from it."}},
				Summary: "Report messages as junk (moved to Junk), as phishing (to Junk too), or as not junk " +
					"(out of Junk to the Inbox, elsewhere where they are); their server learns from it.",
				Class: protocol.ClassChange,
				Params: []protocol.Param{idsParam(),
					// The command line says the kind as a word: mail report junk|phishing|not-junk.
					{Name: "phishing", Kind: protocol.KindBool, CLIHidden: true, Help: "Report them as phishing"},
					{Name: "notJunk", Kind: protocol.KindBool, CLIName: "not-junk", CLIHidden: true, Help: "Report them as not junk"}},
				Trusted: outcomeTrusted,
			},
			Run:      d.report,
			Accounts: d.idAccounts,
		},
		{
			Command: protocol.Command{
				Name: "mail.archive", CLIPath: "mail archive", Title: "Archive messages", Group: group,
				Summary: "Move messages to the Archive of their account.",
				Class:   protocol.ClassChange,
				Params:  []protocol.Param{idsParam()},
				Trusted: outcomeTrusted,
			},
			Accounts: d.idAccounts,
			Run: func(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
				return d.each(ctx, req, "Archived", CodeNoArchive, func(id model.MessageID) []model.Action {
					return []model.Action{model.Move(id, model.FolderArchive)}
				})
			},
		},
		{
			Command: protocol.Command{
				Name: "mail.delete", CLIPath: "mail delete", Title: "Delete messages", Group: group,
				Summary: "Delete messages. They go to the Trash; deleted from the Trash, they are gone for good.",
				Class:   protocol.ClassDelete,
				Params:  []protocol.Param{idsParam()},
				Trusted: outcomeTrusted,
			},
			Run: func(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
				return d.each(ctx, req, "Deleted", CodeNoFolder, func(id model.MessageID) []model.Action {
					return []model.Action{model.Delete(id)}
				})
			},
			Confirm:  d.confirmDelete,
			Accounts: d.idAccounts,
		},
		unsubscribeSpec(d),
	}, folderSpecs(d)...)
}

func (d Deps) mark(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	read, hasRead := req.Params["read"]
	flagged, hasFlagged := req.Params["flagged"]
	if !hasRead && !hasFlagged {
		return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed,
			Msg: "say how to mark them: read or unread, flagged or not", Param: "read"}
	}
	return d.each(ctx, req, "Marked", CodeNoFolder, func(id model.MessageID) []model.Action {
		var actions []model.Action
		if hasRead {
			actions = append(actions, model.SetRead(id, read == protocol.BoolYes))
		}
		if hasFlagged {
			actions = append(actions, model.SetFlagged(id, flagged == protocol.BoolYes))
		}
		return actions
	})
}

func (d Deps) move(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	folder, kind := req.Params["folder"], req.Params["kind"]
	if (folder == "") == (kind == "") {
		return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed,
			Msg: "say which folder to move them to, or which kind of folder, not both", Param: "folder"}
	}
	if kind != "" {
		return d.each(ctx, req, "Moved", CodeNoFolder, func(id model.MessageID) []model.Action {
			return []model.Action{model.Move(id, model.FolderKind(kind))}
		})
	}
	to, err := model.ParseFolderID(folder)
	if err != nil {
		return d.moveByName(ctx, req, folder)
	}
	switch f, err := d.Mail.Folder(ctx, to); {
	case err == nil && f.Kind == model.FolderTrash:
		return commands.Result{}, &commands.Failure{Code: CodeUseDelete, Msg: "moving mail to the Trash is deleting it", Use: "mail.delete"}
	case err != nil && !errors.Is(err, mailservice.ErrNoSuchFolder):
		return commands.Result{}, failure(err)
	}
	return d.each(ctx, req, "Moved", CodeNoFolder, func(id model.MessageID) []model.Action {
		return []model.Action{model.MoveTo(id, to)}
	})
}

// moveByName moves each message to the folder its own account has of that name or path, any
// case: a whole path before a name. An account with none fails its messages with no_folder, one
// with several of the name with folder_ambiguous, and its Trash with use_delete; the others move.
func (d Deps) moveByName(ctx context.Context, req commands.Request, name string) (commands.Result, error) {
	found := map[model.AccountID]folderMatch{}
	res, err := d.eachOutcome(ctx, req, "Moved", CodeNoFolder, func(id model.MessageID) ([]model.Action, string) {
		row, err := d.Mail.Message(ctx, id)
		if err != nil {
			return nil, changeCode(err, CodeNoFolder)
		}
		m, known := found[row.Account]
		if !known {
			m = d.folderNamed(ctx, row.Account, name)
			found[row.Account] = m
		}
		switch {
		case m.code != "":
			return nil, m.code
		case m.folder.Kind == model.FolderTrash:
			return nil, CodeUseDelete
		}
		return []model.Action{model.MoveTo(id, m.folder.ID)}, ""
	})
	// The name is the Trash for every message: a delete, refused as a whole as by the Trash's id.
	if a, ok := res.Payload.(OutcomesAnswer); err == nil && ok && len(a.Results) > 0 &&
		!slices.ContainsFunc(a.Results, func(o Outcome) bool { return o.Code != CodeUseDelete }) {
		return commands.Result{}, &commands.Failure{Code: CodeUseDelete, Msg: "moving mail to the Trash is deleting it", Use: "mail.delete"}
	}
	return res, err
}

// folderMatch is the folder a name finds in one account, or the code of why there is none.
type folderMatch struct {
	folder model.Folder
	code   string
}

// folderNamed is the account's one folder whose path, as shown, or else whose name is name, any case.
func (d Deps) folderNamed(ctx context.Context, account model.AccountID, name string) folderMatch {
	folders, err := d.Mail.Folders(ctx, account)
	if err != nil {
		return folderMatch{code: changeCode(err, CodeNoFolder)}
	}
	var byPath, byName []model.Folder
	for _, f := range folders {
		if strings.EqualFold(mailservice.ShownPath(f), name) || strings.EqualFold(f.Path, name) {
			byPath = append(byPath, f)
		} else if strings.EqualFold(f.Name, name) {
			byName = append(byName, f)
		}
	}
	for _, matches := range [][]model.Folder{byPath, byName} {
		switch len(matches) {
		case 0:
			continue
		case 1:
			return folderMatch{folder: matches[0]}
		}
		return folderMatch{code: CodeFolderAmbiguous}
	}
	return folderMatch{code: CodeNoFolder}
}

func (d Deps) report(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	phishing, notJunk := req.Params["phishing"] == protocol.BoolYes, req.Params["notJunk"] == protocol.BoolYes
	if phishing && notJunk {
		return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed,
			Msg: "report them as phishing or as not junk, not both", Param: "phishing"}
	}
	to, report := model.FolderJunk, model.ReportJunk
	switch {
	case phishing:
		report = model.ReportPhishing
	case notJunk:
		to, report = model.FolderInbox, model.ReportNotJunk
	}
	return d.each(ctx, req, "Reported", CodeNoFolder, func(id model.MessageID) []model.Action {
		if report == model.ReportNotJunk {
			if folder, stays := d.notJunkStays(ctx, id); stays {
				a := model.MoveTo(id, folder)
				a.Report = report
				return []model.Action{a}
			}
		}
		return []model.Action{model.MoveReported(id, to, report)}
	})
}

// notJunkStays is the message's folder when not junk leaves it where it is: anywhere but Junk (a
// message marked phishing in Archive is told not junk there). Out of Junk, or a message or
// folder not found, it goes to the Inbox, whose move then answers for it.
func (d Deps) notJunkStays(ctx context.Context, id model.MessageID) (model.FolderID, bool) {
	row, err := d.Mail.Message(ctx, id)
	if err != nil {
		return 0, false
	}
	folder, err := d.Mail.Folder(ctx, row.Folder)
	if err != nil || folder.Kind == model.FolderJunk {
		return 0, false
	}
	return folder.ID, true
}

// each makes the actions for every id through the queue and answers each id's outcome, in the
// order given, an id given twice once: ok, not_found for a message that is not there, noFolder
// for one whose account has no folder to take it, or the queue's own code.
//
// done says what was done, "Moved", for the answer.
func (d Deps) each(ctx context.Context, req commands.Request, done string, noFolder string, actions func(model.MessageID) []model.Action) (commands.Result, error) {
	return d.eachOutcome(ctx, req, done, noFolder, func(id model.MessageID) ([]model.Action, string) {
		return actions(id), ""
	})
}

// eachOutcome is each, with an id's actions refused before the queue by a code other than "".
func (d Deps) eachOutcome(ctx context.Context, req commands.Request, done string, noFolder string, actions func(model.MessageID) ([]model.Action, string)) (commands.Result, error) {
	ids, err := messageIDs(req.Params["ids"])
	if err != nil {
		return commands.Result{}, err
	}
	// Every id's changes in one transaction of the owner's (Queue.DoAll).
	answer := OutcomesAnswer{Results: make([]Outcome, 0, len(ids))}
	ops := make([]mailservice.Op, 0, len(ids))
	refusals := make([]string, len(ids))
	for i, id := range ids {
		if err := ctx.Err(); err != nil {
			return commands.Result{}, err
		}
		todo, refused := actions(id)
		if refusals[i] = refused; refused != "" {
			todo = nil
		}
		ops = append(ops, mailservice.Op{Actions: todo})
	}
	outcomes, err := d.Mail.Queue().DoAll(ctx, ops)
	if err != nil {
		return commands.Result{}, err
	}
	ok := 0
	for i, id := range ids {
		outcome := Outcome{ID: id.Wire(), Outcome: OutcomeOK}
		switch {
		case refusals[i] != "":
			outcome.Outcome, outcome.Code = OutcomeFailed, refusals[i]
		case i < len(outcomes) && outcomes[i].Err != nil:
			outcome.Outcome, outcome.Code = OutcomeFailed, changeCode(outcomes[i].Err, noFolder)
		}
		if outcome.Outcome == OutcomeOK {
			ok++
		}
		answer.Results = append(answer.Results, outcome)
	}
	text := done + " " + noun(ok, "message") + "."
	if failed := len(ids) - ok; failed > 0 {
		text = fmt.Sprintf("%s %d of %d messages; %d could not be.", done, ok, len(ids), failed)
	}
	return commands.Result{Payload: answer, Answer: text}, nil
}

// changeCode is a queued change's failure as one id's code.
func changeCode(err error, noFolder string) string {
	var se *mailservice.SyncError
	switch {
	case errors.Is(err, mailservice.ErrNoSuchMessage):
		return protocol.CodeNotFound
	case errors.Is(err, mailservice.ErrNoSuchFolder):
		return noFolder
	case errors.As(err, &se):
		return se.Code()
	}
	return "failed"
}

// messageIDs are a change's ids, each once in the order first given: at most maxIDs, and every
// one a message's id, else nothing is done.
func messageIDs(text string) ([]model.MessageID, error) {
	parts := strings.Split(text, ",")
	if len(parts) > maxIDs {
		return nil, commands.Fail(protocol.CodeResolveFailed, "%d messages at once is more than the %d Outwright takes; do them in parts", len(parts), maxIDs)
	}
	seen := make(map[model.MessageID]bool, len(parts))
	out := make([]model.MessageID, 0, len(parts))
	for _, p := range parts {
		id, err := messageID(strings.TrimSpace(p))
		if err != nil {
			return nil, err
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

// idAccounts is the accounts a change's ids belong to, each once in the order first met; an id no
// message has belongs to none.
func (d Deps) idAccounts(ctx context.Context, req commands.Request) ([]model.AccountID, error) {
	ids, err := messageIDs(req.Params["ids"])
	if err != nil {
		return nil, err
	}
	var out []model.AccountID
	for _, id := range ids {
		row, err := d.Mail.Message(ctx, id)
		switch {
		case errors.Is(err, mailservice.ErrNoSuchMessage):
			continue
		case err != nil:
			return nil, err
		}
		if !slices.Contains(out, row.Account) {
			out = append(out, row.Account)
		}
	}
	return out, nil
}

// confirmDelete is the one question a delete asks the owner, for the whole call: how many
// messages, how many of them are already in the Trash and so go for good, and the first
// subjects. The transport makes the text safe for a system alert.
func (d Deps) confirmDelete(req commands.Request) protocol.Ask {
	ids, err := messageIDs(req.Params["ids"])
	if err != nil {
		return protocol.Ask{Text: "Delete messages?"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
	defer cancel()
	subjects := []string{}
	kinds := map[model.FolderID]model.FolderKind{}
	permanent := 0
	for _, id := range ids {
		row, err := d.Mail.Message(ctx, id)
		if err != nil {
			continue
		}
		if len(subjects) < askedSubjects {
			subjects = append(subjects, strconv.Quote(row.Subject))
		}
		kind, known := kinds[row.Folder]
		if !known {
			if f, err := d.Mail.Folder(ctx, row.Folder); err == nil {
				kind = f.Kind
			}
			kinds[row.Folder] = kind
		}
		if kind == model.FolderTrash {
			permanent++
		}
	}
	text := "Delete 1 message?"
	if len(ids) != 1 {
		text = fmt.Sprintf("Delete %d messages?", len(ids))
	}
	switch {
	case permanent == 0:
	case permanent == len(ids) && permanent == 1:
		text += " It is in the Trash and is deleted permanently."
	case permanent == len(ids):
		text += " They are in the Trash and are deleted permanently."
	case permanent == 1:
		text += " 1 of them is in the Trash and is deleted permanently."
	default:
		text += fmt.Sprintf(" %d of them are in the Trash and are deleted permanently.", permanent)
	}
	report, _ := json.Marshal(map[string]any{"messages": len(ids), "permanent": permanent, "subjects": subjects})
	return protocol.Ask{Text: text, Report: report}
}
