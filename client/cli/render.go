// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/protocol"
)

// renderer prints what the daemon answers: progress to stderr, the answer and its payload to
// stdout, or only the payload as JSON.
type renderer struct {
	out, err io.Writer
	json     bool
	// command is the command whose answer this is, for the shape it is shown in.
	command string
	// terminal is whether err is a terminal, which a pairing code is drawn on as a QR code.
	terminal bool
	// cat is the daemon's catalog, for an error's command and param in the command line's terms;
	// args the words the command was run with.
	cat  protocol.Catalog
	args []string
	// accounts is each account's address by its id, which an account is shown by; nil shows ids.
	accounts map[string]string
	// folders is each folder's path by its id, which a piece of work names its folder by; a folder
	// not in it is left out.
	folders map[string]string
	// calendars is each calendar's name by its id, which a calendar is shown by; nil shows ids.
	calendars map[string]string
	// books is each address book's name by its id, which a book is shown by; nil shows ids.
	books map[string]string
}

// account is how an account is shown: by its address, its id when the daemon did not say it.
func (r renderer) account(id string) string {
	if address, ok := r.accounts[id]; ok {
		return address
	}
	return id
}

func (r renderer) progress(e protocol.Event) {
	if e.Type != protocol.TypeProgress {
		return
	}
	// The pairing code is drawn to scan, its text under it.
	if code, ok := pairingCode(e.Payload); ok {
		if note := strings.TrimSpace(strings.TrimSuffix(e.Note, code)); note != "" {
			fmt.Fprintln(r.err, "…", note)
		}
		if r.terminal {
			_ = drawQR(r.err, code)
		} else {
			fmt.Fprintln(r.err, code)
		}
		return
	}
	if e.Note != "" {
		fmt.Fprintln(r.err, "…", e.Note)
	}
	// A move's confirmation code, and a page to approve the other device's sign-in on, are shown
	// under the note.
	var step struct {
		Step     string `json:"step"`
		Code     string `json:"code"`
		URI      string `json:"uri"`
		UserCode string `json:"userCode"`
	}
	if len(e.Payload) == 0 || json.Unmarshal(e.Payload, &step) != nil {
		return
	}
	switch {
	case step.Step == "confirm" && step.Code != "":
		fmt.Fprintln(r.err, "   ", oneLine(step.Code))
	case step.Step == "approve" && step.URI != "":
		fmt.Fprintln(r.err, "   ", oneLine(step.URI))
		if step.UserCode != "" {
			fmt.Fprintln(r.err, "   ", oneLine(step.UserCode))
		}
	}
}

func (r renderer) end(e protocol.Event) int {
	if e.Type == protocol.TypeError {
		r.failure(e)
		return exitFor(e)
	}
	if r.json {
		r.payload(e.Payload)
		return exitDone
	}
	if e.Answer != "" {
		answer := e.Answer
		// A contact list counts people, as its rows do.
		var a contactsAnswer
		if r.command == "contacts.search" && json.Unmarshal(e.Payload, &a) == nil && a.Contacts != nil {
			answer = recount(answer, len(samePeople(a)))
		}
		fmt.Fprintln(r.out, answer)
	}
	if len(e.Payload) > 0 && r.sentenceAlone() {
		r.failedOutcomes(e.Payload)
	} else if len(e.Payload) > 0 && !r.shown(e.Payload) {
		r.readable(e.Payload)
	}
	return exitDone
}

// failure writes an error: as JSON with --json, else its message with the param at fault as its
// option and the command to use instead as its path.
func (r renderer) failure(e protocol.Event) {
	if r.json {
		b, _ := json.Marshal(struct {
			Code  string `json:"code"`
			Msg   string `json:"msg"`
			Use   string `json:"use,omitempty"`
			Param string `json:"param,omitempty"`
		}{e.Code, e.Msg, e.Use, e.Param})
		fmt.Fprintln(r.err, string(b))
		return
	}
	msg := e.Msg
	if e.Code == protocol.CodeDeclined {
		// The daemon's reason, as the person it asked reads it.
		switch e.Msg {
		case protocol.DeclinedNoAnswer:
			msg = "it was not confirmed in Outwright in time, so nothing was done"
		case protocol.DeclinedSaidNo:
			msg = "it was declined in Outwright, so nothing was done"
		}
	}
	if option := paramOption(r.cat, r.command, e.Param); option != "" {
		msg = option + ": " + msg
	}
	fmt.Fprintln(r.err, "outwright:", msg)
	if path := commandPath(r.cat, e.Use); path != "" {
		fmt.Fprintf(r.err, "Use %s instead.\n", path)
	}
}

func (r renderer) payload(p json.RawMessage) {
	if len(p) == 0 {
		fmt.Fprintln(r.out, "null")
		return
	}
	var b bytes.Buffer
	if json.Indent(&b, p, "", "  ") != nil {
		fmt.Fprintln(r.out, string(p))
		return
	}
	fmt.Fprintln(r.out, b.String())
}

func (r renderer) fail(err error) int {
	var ee *client.EventError
	if errors.As(err, &ee) {
		return r.end(protocol.Event{Type: protocol.TypeError, Code: ee.Code, Msg: ee.Msg, Use: ee.Use, Param: ee.Param})
	}
	fmt.Fprintln(r.err, "outwright:", err)
	return exitFailed
}

func (r renderer) jobs(jobs []protocol.JobSnapshot) {
	if r.json {
		b, _ := json.Marshal(jobs)
		r.payload(b)
		return
	}
	// What is being done now: running, or waiting on the owner.
	jobs = slices.DeleteFunc(slices.Clone(jobs), func(j protocol.JobSnapshot) bool {
		return j.State != protocol.JobRunning && j.State != protocol.JobWaiting
	})
	if len(jobs) == 0 {
		fmt.Fprintln(r.out, "Nothing is being done now.")
		return
	}
	w := tabwriter.NewWriter(r.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "JOB\tDOING\tSTATE\tSINCE\tWHY")
	for _, j := range jobs {
		doing := strings.TrimPrefix(commandPath(r.cat, j.Command), "outwright ")
		if doing == "" {
			doing = j.Command
		}
		state := "running"
		if j.State == protocol.JobWaiting {
			state = "waiting for you"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", j.ID, oneLine(doing), state, dateTime(j.Started), oneLine(j.Reason))
	}
	_ = w.Flush()
}

// aliasSummary is an alias's line in the list: its command's first sentence and what the alias
// fixes, in a word.
func aliasSummary(c protocol.Command, a protocol.CLIAlias) string {
	if a.Summary != "" {
		return firstSentence(a.Summary)
	}
	var fixed []string
	for _, p := range c.Params {
		v, ok := a.Params[p.Name]
		switch {
		case !ok:
		case v == protocol.BoolYes:
			fixed = append(fixed, strings.ReplaceAll(optionName(p), "-", " "))
		case v != protocol.BoolNo:
			fixed = append(fixed, strings.ReplaceAll(v, "_", " "))
		}
	}
	if len(fixed) == 0 {
		return firstSentence(c.Summary)
	}
	return strings.TrimSuffix(firstSentence(c.Summary), ".") + " (" + strings.Join(fixed, ", ") + ")."
}

// shellWord is a word as a shell reads it back: as it is when it holds nothing a shell treats
// specially, else in single quotes; someone else's text on one line.
func shellWord(w string) string {
	w = oneLine(w)
	if w != "" && strings.IndexFunc(w, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./:@=+,%", r))
	}) < 0 {
		return w
	}
	return "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
}
