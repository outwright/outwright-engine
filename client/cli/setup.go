// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/outwright/outwright-engine/protocol"
)

// wording is a text of a setup question in English and Swedish.
type wording struct {
	English string `json:"en"`
	Swedish string `json:"sv"`
}

func (w wording) in(swedish bool) string {
	if swedish && w.Swedish != "" {
		return w.Swedish
	}
	return w.English
}

// setupQuestion is a setup question's report as protocol.md has it. Every label in it comes from
// the setup, which is hostile: shown on one line, cleaned.
type setupQuestion struct {
	Kind    string `json:"kind"`
	Account string `json:"account"`
	Here    string `json:"here"`
	There   string `json:"there"`
	Items   []struct {
		Kind  string `json:"kind"`
		Label string `json:"label"`
	} `json:"items"`
	LeftOff []string `json:"leftOff"`
	Title   wording  `json:"title"`
	Text    wording  `json:"text"`
	Use     wording  `json:"use"`
	Keep    wording  `json:"keep"`
}

// maxTries is how often a question is put again on an answer it does not know.
const maxTries = 3

// swedishTerminal is whether the terminal's locale is Swedish: LC_ALL, else LC_MESSAGES, else
// LANG.
func swedishTerminal() bool {
	for _, name := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if v := os.Getenv(name); v != "" {
			return strings.HasPrefix(strings.ToLower(v), "sv")
		}
	}
	return false
}

// askSetup answers a setup question on the terminal, one at a time: the list with a switch per
// account and then whether to go on, the sending side's yes or no (no unless said), or a difference with use, keep or stop. The end of the input,
// or an answer not understood, stops with nothing brought here.
func askSetup(in *bufio.Reader, out io.Writer, q protocol.Ask, swedish bool) (protocol.Answer, error) {
	stop := protocol.Answer{Text: protocol.AnswerCancel}
	var sq setupQuestion
	if json.Unmarshal(q.Report, &sq) != nil {
		return stop, nil
	}
	fmt.Fprintln(out, oneLine(sq.Title.in(swedish)))
	fmt.Fprintln(out, oneLine(sq.Text.in(swedish)))
	yes, no := "y", "n"
	if swedish {
		yes = "j"
	}
	if sq.Kind == "code" {
		fmt.Fprint(out, "> ")
		line, err := in.ReadString('\n')
		if typed := strings.TrimSpace(line); typed != "" && (err == nil || line != "") {
			return protocol.Answer{Text: typed}, nil
		}
		return stop, nil
	}
	if sq.Kind == "send" {
		for _, item := range sq.Items {
			fmt.Fprintf(out, "  %s\n", oneLine(item.Label))
		}
		if send, ok := yesNo(in, out, oneLine(sq.Use.in(swedish))+"?", false, yes, no); !ok || !send {
			return stop, nil
		}
		return protocol.Answer{Text: protocol.AnswerUse}, nil
	}
	if sq.Kind == "list" {
		var leaveOff []string
		for _, item := range sq.Items {
			label := oneLine(item.Label)
			if item.Kind != "account" {
				fmt.Fprintf(out, "  %s\n", label)
				continue
			}
			off := slices.Contains(sq.LeftOff, strings.ToLower(item.Label))
			on, ok := yesNo(in, out, "  "+label, !off, yes, no)
			if !ok {
				return stop, nil
			}
			if !on {
				leaveOff = append(leaveOff, item.Label)
			}
		}
		if goOn, ok := yesNo(in, out, oneLine(sq.Use.in(swedish))+"?", true, yes, no); !ok || !goOn {
			return stop, nil
		}
		return protocol.Answer{Text: protocol.AnswerUse, LeaveOff: leaveOff}, nil
	}
	if sq.Here != "" || sq.There != "" {
		fmt.Fprintf(out, "  %s → %s\n", oneLine(sq.Here), oneLine(sq.There))
	}
	cancel := "Stop"
	if swedish {
		cancel = "Avbryt"
	}
	answers := []protocol.Answer{{Text: protocol.AnswerUse}, {Text: protocol.AnswerKeep}, stop}
	words := []string{oneLine(sq.Use.in(swedish)), oneLine(sq.Keep.in(swedish)), cancel}
	letters := letterFor(words, []string{"u", "k", "c"})
	shown := make([]string, len(words))
	for i, w := range words {
		shown[i] = "(" + letters[i] + ") " + w
	}
	prompt := strings.Join(shown, "  ") + ": "
	for range maxTries {
		fmt.Fprint(out, prompt)
		line, err := in.ReadString('\n')
		if err != nil && line == "" {
			return stop, nil
		}
		typed := strings.ToLower(strings.TrimSpace(line))
		if i := slices.Index(letters, typed); i >= 0 {
			return answers[i], nil
		}
		// The letters before they followed the words still answer, where no word took them.
		if i := slices.Index([]string{"u", "k", "c"}, typed); i >= 0 && !slices.Contains(letters, typed) {
			return answers[i], nil
		}
	}
	return stop, nil
}

// letterFor is the letter a person types for each word: its first letter no word before took,
// else its fallback, else the first letter of the alphabet free.
func letterFor(words, fallback []string) []string {
	out := make([]string, len(words))
	for i, w := range words {
		taken := func(l string) bool { return slices.Contains(out[:i], l) }
		for _, l := range slices.Concat(strings.Split(strings.ToLower(w), ""), fallback[i:i+1], strings.Split("abcdefghijklmnopqrstuvwxyz", "")) {
			if r := []rune(l); len(r) == 1 && unicode.IsLetter(r[0]) && !taken(l) {
				out[i] = l
				break
			}
		}
	}
	return out
}

// yesNo asks prompt with the default given, answering the choice and whether one was made.
func yesNo(in *bufio.Reader, out io.Writer, prompt string, deflt bool, yes, no string) (bool, bool) {
	hint := strings.ToUpper(yes) + "/" + no
	if !deflt {
		hint = yes + "/" + strings.ToUpper(no)
	}
	for range maxTries {
		fmt.Fprintf(out, "%s [%s] ", prompt, hint)
		line, err := in.ReadString('\n')
		if err != nil && line == "" {
			return false, false
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "":
			return deflt, true
		case yes, "y":
			return true, true
		case no:
			return false, true
		}
	}
	return false, false
}
