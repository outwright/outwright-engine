// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/outwright/outwright-engine/protocol"
)

// commandPath is how a person runs the command named name: "outwright" and its path, or the path
// of the command that runs it in its place; empty when the command line does not run it.
func commandPath(cat protocol.Catalog, name string) string {
	for _, c := range cat.Commands {
		if c.Name == name && c.CLIPath != "" {
			return "outwright " + c.CLIPath
		}
	}
	for _, c := range cat.Commands {
		if c.CLIPath != "" && slices.ContainsFunc(c.CLIRoutes, func(r protocol.CLIRoute) bool { return r.Command == name }) {
			return "outwright " + c.CLIPath
		}
	}
	return ""
}

// paramOption is the option a person gives the param of the command named command by, or its
// name for one given as a word; empty for one not offered.
func paramOption(cat protocol.Catalog, command, param string) string {
	for _, c := range cat.Commands {
		if c.Name != command {
			continue
		}
		for _, p := range c.Params {
			switch {
			case p.Name != param || p.CLIHidden:
			case p.Positional > 0:
				return strings.ReplaceAll(optionName(p), "-", " ")
			default:
				return "--" + optionName(p)
			}
		}
	}
	return ""
}

// wantsHelp is whether the words after a command's path ask for its help.
func wantsHelp(args []string) bool {
	return slices.Contains(args, "--help") || slices.Contains(args, "-h")
}

// firstSentence is a summary's first sentence, for the list of every command.
func firstSentence(s string) string {
	if i := strings.Index(s, ". "); i >= 0 {
		return s[:i+1]
	}
	return s
}

// accountNote is how a person names an account, said wherever an account is asked for.
const accountNote = "An account is named by its number in outwright accounts, its name or its address."

// positionals are the words a command takes without an option, in their order.
func positionals(cmd *protocol.Command) []protocol.Param {
	var out []protocol.Param
	for _, p := range cmd.Params {
		if p.Positional > 0 && !p.CLIHidden {
			out = append(out, p)
		}
	}
	slices.SortStableFunc(out, func(a, b protocol.Param) int { return cmp.Compare(a.Positional, b.Positional) })
	return out
}

// wordName is how a word given without an option is shown: <account>.
func wordName(p protocol.Param) string {
	return "<" + strings.ReplaceAll(optionName(p), "-", " ") + ">"
}

// usageLine is how a command is written: outwright, its path, its words and [options].
func usageLine(at found) string {
	usage := []string{"usage: outwright", at.path}
	for _, p := range positionals(at.cmd) {
		word := wordName(p)
		if !p.Required {
			word = "[" + word + "]"
		}
		usage = append(usage, word)
	}
	if len(settingsOf(at.cmd)) > 0 {
		usage = append(usage, "<setting>", "<value>")
	}
	return strings.Join(append(usage, "[options]"), " ")
}

// settingsOf are the settings a command changes, each written as a setting word and its value.
func settingsOf(cmd *protocol.Command) []protocol.Param {
	var out []protocol.Param
	for _, p := range cmd.Params {
		if p.CLISetting && !p.CLIHidden {
			out = append(out, p)
		}
	}
	return out
}

// takesAccount is whether a person names an account for the command.
func takesAccount(cmd *protocol.Command) bool {
	return slices.ContainsFunc(cmd.Params, func(p protocol.Param) bool { return p.Of == protocol.OfAccount && !p.CLIHidden })
}

// commandHelp writes a command's help: how it is written, what it does, what each word given
// without an option is, and each option.
func commandHelp(w io.Writer, at found) {
	cmd := at.cmd
	fmt.Fprintln(w, usageLine(at))
	summary := cmd.Summary
	for _, a := range cmd.CLIAliases {
		if a.Path == at.path && a.Summary != "" {
			summary = a.Summary
		}
	}
	if summary != "" {
		fmt.Fprintf(w, "\n%s\n", summary)
	}
	t := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if words := positionals(cmd); len(words) > 0 {
		fmt.Fprintln(t)
		for _, p := range words {
			fmt.Fprintf(t, "  %s\t%s\n", wordName(p), optionHelp(p))
		}
	}
	if settings := settingsOf(cmd); len(settings) > 0 {
		fmt.Fprintln(t, "\nSettings:")
		for _, p := range settings {
			fmt.Fprintf(t, "  %s\t%s\n", optionName(p), optionHelp(p))
		}
		if cmd.Name == "accounts.set" {
			fmt.Fprintln(t, "  …\tThe account's other settings (signature, notifications, gate.send, …): outwright accounts get <account> lists them")
		}
	}
	listed := false
	heading := func() {
		if !listed {
			fmt.Fprintln(t, "\nOptions:")
			listed = true
		}
	}
	for _, p := range cmd.Params {
		if p.CLIHidden || p.Secret || p.CLISetting || p.Positional > 0 {
			continue
		}
		if _, fixed := at.fixed[p.Name]; fixed {
			continue
		}
		heading()
		fmt.Fprintf(t, "  %s\t%s\n", optionUsage(p), optionHelp(p))
	}
	// The mail list takes the command line's own --since.
	if cmd.Name == "mail.list" {
		heading()
		fmt.Fprintln(t, "  --since <day or time>\tFrom when: monday, '2026-11-27 10:00', or all; the last 7 days when left out")
		fmt.Fprintln(t, "  --unread, --flagged, --attachments\tOnly unread mail, flagged mail, or mail with attachments")
	}
	// A command that saves a file takes the command line's own --out and --force.
	if fileWriters[cmd.Name] || cmd.CLIFile != nil {
		heading()
		fmt.Fprintln(t, "  --out <file>\tWhere to save it; - writes it to the standard output; a name of its own when left out")
		fmt.Fprintln(t, "  --force\tWrite over a file that is there")
	}
	// A secret is never an option: the command asks for it when it runs, and says so here.
	asked := false
	for _, p := range cmd.Params {
		if !p.Secret || p.CLIHidden {
			continue
		}
		if !asked {
			fmt.Fprintln(t, "\nIt asks for, when it runs:")
			asked = true
		}
		fmt.Fprintf(t, "  %s\t%s\n", strings.ReplaceAll(optionName(p), "-", " "), optionHelp(p))
	}
	_ = t.Flush()
	if takesAccount(cmd) {
		fmt.Fprintf(w, "\n%s\n", accountNote)
	}
	var also []string
	if cmd.CLIPath != "" && cmd.CLIPath != at.path {
		also = append(also, "outwright "+cmd.CLIPath)
	}
	for _, a := range cmd.CLIAliases {
		if a.Path != at.path {
			also = append(also, "outwright "+a.Path)
		}
	}
	if len(also) > 0 {
		fmt.Fprintf(w, "\nAlso: %s\n", strings.Join(also, ", "))
	}
}

// optionUsage is how an option is written: --name <value>, a choice among words, or a bool's
// --name and its off option.
func optionUsage(p protocol.Param) string {
	name := "--" + optionName(p)
	switch {
	case p.Kind == protocol.KindBool:
		return name + ", --" + offName(p)
	case len(p.Choices) > 0:
		words := offered(p)
		for word, choice := range p.CLIChoices {
			if i := slices.Index(words, choice); i >= 0 {
				words[i] = word
			}
		}
		return name + " " + strings.Join(words, "|")
	}
	return name + " <" + valueWord(p) + ">"
}

// valueWord names what an option takes.
func valueWord(p protocol.Param) string {
	switch {
	case p.Of != "":
		return p.Of
	case p.Kind == protocol.KindDate:
		return "day or time"
	case p.Unit == protocol.UnitMinutes:
		return "how long"
	case p.Kind == protocol.KindInt:
		return "number"
	case p.Kind == protocol.KindData || p.Kind == protocol.KindObjects:
		return "file"
	}
	return "text"
}

// optionHelp is an option's line of help, and whether it may be given again or is needed.
func optionHelp(p protocol.Param) string {
	parts := []string{p.Help}
	if p.Repeat || p.Kind == protocol.KindObjects {
		parts = append(parts, "(again for more)")
	}
	if p.Required {
		parts = append(parts, "(needed)")
	}
	return strings.TrimSpace(strings.Join(parts, " "))
}

// offered are the choices a param offers at the command line: its choices but those it omits.
func offered(p protocol.Param) []string {
	return slices.DeleteFunc(slices.Clone(p.Choices), func(c string) bool { return slices.Contains(p.CLIOmit, c) })
}
