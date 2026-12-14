// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/client/files"
	"github.com/outwright/outwright-engine/protocol"
)

// The params the mail tools share.
var (
	accountParam = protocol.Param{Name: "account", Kind: protocol.KindString,
		Help: "An account by its address or name, such as me@example.org; every account when left out"}
	folderParam = protocol.Param{Name: "folder", Kind: protocol.KindString,
		Help: "A folder by its id, name or path, such as f12 or Receipts; when left out, a query searches every folder and no query lists the Inboxes"}
	limitParam = protocol.Param{Name: "limit", Kind: protocol.KindInt, Help: "At most this many"}
)

// checkMailLimit is how many unread messages check_mail shows when not told.
const checkMailLimit = 10

// The open build's tools join the registry at start. A name taken cannot happen here, and a tool
// it refused would be missing from the build's tool list, which its tests check.
func init() { _ = Register(checkMail, findMail, readMail) }

var checkMail = Tool{
	Name: "check_mail", Brief: "is there new mail: how much is unread, and the newest unread", Title: "Check for new mail", Class: protocol.ClassRead,
	Summary: "Is there new mail: how much is unread in the Inboxes, and the newest unread messages " +
		"(only Focused mail while the owner has Focused on).",
	Params: []protocol.Param{{Name: "limit", Kind: protocol.KindInt, Default: strconv.Itoa(checkMailLimit),
		Help: "At most this many unread messages"}},
	Uses: []string{"mail.unread_count", "mail.search"},
	Call: func(ctx context.Context, c *Call) *sdk.CallToolResult {
		count, countTrusted, res := c.payload(ctx, "mail.unread_count", nil)
		if res != nil {
			return res
		}
		list, listTrusted, res := c.payload(ctx, "mail.search", map[string]string{"query": "folder:inbox is:unread is:focused",
			"limit": strconv.Itoa(c.Int("limit", checkMailLimit))})
		if res != nil {
			return res
		}
		n, _ := count.(map[string]any)
		rows, _ := list.(map[string]any)
		unread, _ := n["unread"].(float64)
		text := strconv.Itoa(int(unread)) + " unread."
		if messages, _ := rows["messages"].([]any); float64(len(messages)) < unread {
			text += " More than shown: find_mail with the query is:unread lists them all."
		}
		comp := newComposite()
		comp.merge(map[string]any{"unread": n["unread"]}, countTrusted)
		comp.merge(map[string]any{"messages": rows["messages"]}, listTrusted)
		return c.shapedComposite(ctx, comp, text)
	},
}

var findMail = Tool{
	Name: "find_mail", Brief: "list the Inboxes or a folder, or search mail; a conversation, files, people", Title: "Find mail", Class: protocol.ClassRead,
	Summary: "List or search mail, newest first: no query lists the Inboxes; a query searches in the language below; " +
		"also a conversation's messages, the files mail carries, and the people mail went to and from.",
	Params: []protocol.Param{
		{Name: "query", Kind: protocol.KindQuery, Help: "What to look for, such as from:bo invoice is:unread"},
		folderParam, accountParam,
		{Name: "thread", Kind: protocol.KindID, Help: "A conversation's messages, oldest first, such as t123"},
		{Name: "ids", Kind: protocol.KindIDs, Help: "These messages, as other answers named them, such as m12"},
		{Name: "show", Kind: protocol.KindString, Choices: []string{"messages", "files", "people"}, Default: "messages",
			Help: "messages; files: the attachments of the mail found; people: who mail went to and from, the most first"},
		{Name: "older", Kind: protocol.KindBool, Default: protocol.BoolNo,
			Help: "Ask the mail servers too, for older mail not kept here yet"},
		limitParam,
	},
	Uses: []string{"mail.search", "mail.list", "mail.rows", "mail.thread", "mail.files", "mail.people", "mail.fetch_older", "mail.folders"},
	Call: func(ctx context.Context, c *Call) *sdk.CallToolResult {
		limit := map[string]string{}
		if c.Has("limit") {
			limit["limit"] = c.Arg("limit")
		}
		switch {
		case c.Arg("show") == "people":
			if c.Has("query") || c.Has("account") || c.Has("folder") || c.Has("thread") || c.Has("ids") {
				return failed("the people mail went to and from are everyone's: show people takes only limit")
			}
			return c.Answer(ctx, "mail.people", limit)
		case c.Arg("show") == "files" && (c.Has("ids") || c.Has("thread")):
			return failed("show files lists the files of the mail a search finds: a message's files are listed by read_mail")
		case c.Has("ids"):
			return c.Answer(ctx, "mail.rows", map[string]string{"ids": c.Arg("ids")})
		case c.Has("thread"):
			return c.Answer(ctx, "mail.thread", c.pick("thread", "folder"))
		}
		query := c.Arg("query")
		if c.Has("account") {
			query = join(query, key("account", c.Arg("account")))
		}
		if c.Arg("show") == "files" {
			limit["query"] = join(query, key("folder", c.Arg("folder")))
			return c.Answer(ctx, "mail.files", limit)
		}
		folderOf := c.Arg("folder")
		if c.Arg("query") == "" && c.Has("account") && c.Has("folder") {
			// An account's folder is listed, as a folder alone is: a search with no words asks the
			// servers nothing. The account narrows the name, which two accounts may share.
			id, res := c.folderIn(ctx, c.Arg("account"), c.Arg("folder"))
			if res != nil {
				return res
			}
			folderOf = id
			query = ""
		}
		if query != "" {
			folder := key("folder", c.Arg("folder"))
			if folder == "" && c.Arg("query") == "" {
				folder = "folder:inbox"
			}
			limit["query"] = join(query, folder)
			if c.Yes("older") {
				limit["server"] = protocol.BoolYes
				c.reshape = countBroughtIn
			}
			return c.Answer(ctx, "mail.search", limit)
		}
		if c.Yes("older") && !c.Paged() {
			if _, _, res := c.payload(ctx, "mail.fetch_older", folderParams(folderOf)); res != nil {
				return res
			}
		}
		if folderOf != "" {
			limit["folder"] = folderOf
		}
		return c.Answer(ctx, "mail.list", limit)
	},
}

// countBroughtIn tells how many messages a search on the servers brought in instead of listing
// their ids, which an agent cannot use: the rows found are the answer.
func countBroughtIn(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	ids, ok := m["brought_in"].([]any)
	if !ok {
		return v
	}
	out := make(map[string]any, len(m))
	for k, val := range m {
		out[k] = val
	}
	delete(out, "brought_in")
	out["brought_in_count"] = len(ids)
	return out
}

func folderParams(folder string) map[string]string {
	if folder == "" {
		return map[string]string{}
	}
	return map[string]string{"folder": folder}
}

// key is a search key with its value quoted, or "" for no value: a quote in the value is dropped,
// so it cannot end the value and open a key of its own.
func key(name, value string) string {
	value = strings.TrimSpace(strings.ReplaceAll(value, `"`, ""))
	if value == "" {
		return ""
	}
	return name + `:"` + value + `"`
}

func join(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " ")
}

var readMail = Tool{
	Name: "read_mail", Brief: "a message or a conversation as text; an attachment", Title: "Read mail", Class: protocol.ClassRead,
	Summary: "Read a message, or a whole conversation, as text (an HTML message as Markdown), with its attachments listed; " +
		"one attachment by its number, saved as a file (save) or as its bytes.",
	Params: []protocol.Param{
		{Name: "id", Kind: protocol.KindID, Help: "The message, such as m123"},
		{Name: "thread", Kind: protocol.KindID, Help: "Every message of this conversation instead, such as t123"},
		{Name: "attachment", Kind: protocol.KindInt, Help: "An attachment: its number, from 0, as reading the message lists them; its bytes, or saved as a file with save"},
		{Name: "save", Kind: protocol.KindBool, Default: protocol.BoolNo,
			Help: "With attachment: save it as a file in Outwright's folder in Downloads instead of being given its bytes; the answer is the file's path"},
		{Name: "html", Kind: protocol.KindBool, Default: protocol.BoolNo,
			Help: "The HTML as sent, besides the text, and every link in full, a plain-text mail's too (without it, long links are written short)"},
		{Name: "headers", Kind: protocol.KindBool, Default: protocol.BoolNo,
			Help: "Every header field the message came with, in its order (such as Received, Authentication-Results and List-Unsubscribe)"},
	},
	Uses: []string{"mail.read", "mail.attachment"},
	Call: func(ctx context.Context, c *Call) *sdk.CallToolResult {
		if c.Has("id") == c.Has("thread") {
			return failed("give the message (id) or the conversation (thread), one of the two")
		}
		if c.Yes("save") && !c.Has("attachment") {
			return failed("save saves an attachment: give its number (attachment) too")
		}
		if c.Has("attachment") {
			if !c.Has("id") {
				return failed("an attachment is of one message: give its id")
			}
			if c.Yes("save") {
				return saveAttachment(ctx, c)
			}
			return c.AnswerNamed(ctx, "mail.attachment", map[string]string{"id": c.Arg("id"), "index": c.Arg("attachment")},
				map[string]string{"index": "attachment"})
		}
		body := "markdown"
		if c.Yes("html") {
			body = "markdown+html"
		}
		p := map[string]string{"body": body}
		// Asked for the HTML as sent, every link is given whole, a plain-text mail's included.
		links := shortLinks
		if c.Yes("html") {
			links = func(v any) any { return v }
		}
		c.reshape = links
		if !c.Yes("headers") {
			c.reshape = func(v any) any { return links(withoutHeaders(v)) }
		}
		if c.Has("id") {
			p["id"] = c.Arg("id")
		} else {
			p["thread"] = c.Arg("thread")
		}
		return c.Answer(ctx, "mail.read", p)
	},
}

// withoutHeaders is a mail.read answer without its messages' header fields, which an agent is given
// only when it asks for them: every field of every message would fill its context for little.
func withoutHeaders(v any) any {
	answer, ok := v.(map[string]any)
	if !ok {
		return v
	}
	messages, ok := answer["messages"].([]any)
	if !ok {
		return v
	}
	out := make(map[string]any, len(answer))
	for k, val := range answer {
		out[k] = val
	}
	kept := make([]any, 0, len(messages))
	for _, m := range messages {
		if fields, ok := m.(map[string]any); ok {
			trimmed := make(map[string]any, len(fields))
			for k, val := range fields {
				if k != "headers" {
					trimmed[k] = val
				}
			}
			m = trimmed
		}
		kept = append(kept, m)
	}
	out["messages"] = kept
	return out
}

// saveAttachment reads the attachment of the call from the daemon, inline or in pieces, and writes
// it as a file of its own in Outwright's folder (files.SavedFolder), named by the message and the
// attachment's number: the agent is given the file's path, never its bytes, and never chooses where
// it goes.
func saveAttachment(ctx context.Context, c *Call) *sdk.CallToolResult {
	end, err := c.Run(ctx, "mail.attachment", map[string]string{"id": c.Arg("id"), "index": c.Arg("attachment")})
	if err != nil {
		return failed("the daemon did not answer: " + c.secretsFor("mail.attachment").Text(err.Error()))
	}
	if end.Type != protocol.TypeResult {
		if end.Param == "index" {
			end.Param = "attachment"
		}
		return answer(end, c.cursor, nil, c.use, nil)
	}
	var a struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Size     int    `json:"size"`
		Data     string `json:"data"`
		Download string `json:"download"`
	}
	if err := json.Unmarshal(end.Payload, &a); err != nil {
		return failed("the daemon's answer does not read")
	}
	var data []byte
	if a.Download != "" {
		if a.Size <= 0 {
			err = errors.New("the daemon offered an empty download")
		} else if data, err = files.Download(ctx, c.d, a.Download, a.Size); err != nil {
			// The daemon lets go of a download not read to its end only when its last piece is asked.
			files.EndDownload(ctx, c.d, a.Download, a.Size)
		}
	} else if data, err = base64.StdEncoding.DecodeString(a.Data); err == nil && len(data) != a.Size {
		err = fmt.Errorf("%d octets came of the %d the daemon said", len(data), a.Size)
	}
	if err != nil {
		return failed("the attachment did not read: " + err.Error())
	}
	folder, err := files.SavedFolder()
	if err != nil {
		return failed("Outwright's folder in Downloads could not be made: " + err.Error())
	}
	path, err := files.SaveNew(folder, files.SavedName(c.Arg("id"), c.Int("attachment", 0), a.Name), data)
	if err != nil {
		return failed("the attachment was not saved: " + err.Error())
	}
	saved := map[string]any{"path": path, "name": a.Name, "type": a.Type, "size": len(data)}
	return c.Shaped(ctx, saved, fmt.Sprintf("Saved the attachment to %s (%d bytes).", path, len(data)), []string{"path", "size"})
}
