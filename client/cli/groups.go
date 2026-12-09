// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/outwright/outwright-engine/protocol"
)

// group is the commands of one of the catalog's groups that the command line offers, in the
// order of their paths, so a group's word comes first and related commands sit together.
type group struct {
	title    string
	commands []protocol.Command
}

// word is how a person names the group: its title in small letters, without what is no letter or
// digit (S/MIME is smime).
func (g group) word() string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, g.title)
}

// groups are the catalog's groups that have a command the command line offers, in the order the
// catalog first names them.
func groups(cat protocol.Catalog) []group {
	var out []group
	at := map[string]int{}
	for _, c := range cat.Commands {
		if c.CLIPath == "" {
			continue
		}
		i, seen := at[c.Group]
		if !seen {
			i = len(out)
			at[c.Group] = i
			out = append(out, group{title: c.Group})
		}
		out[i].commands = append(out[i].commands, c)
	}
	for _, g := range out {
		slices.SortStableFunc(g.commands, func(a, b protocol.Command) int { return strings.Compare(a.CLIPath, b.CLIPath) })
	}
	return out
}

// groupNamed is the group a word names: a group by its word, any case, else the commands whose
// path starts with the word when more than one does (outwright mail folders: mail folders, mail folders add).
func groupNamed(cat protocol.Catalog, w string) (group, bool) {
	all := groups(cat)
	for _, g := range all {
		if strings.EqualFold(g.word(), w) {
			return g, true
		}
	}
	starting := group{title: w}
	for _, g := range all {
		for _, c := range g.commands {
			if first, _, _ := strings.Cut(c.CLIPath, " "); first == w {
				starting.commands = append(starting.commands, c)
			}
		}
	}
	return starting, len(starting.commands) > 1
}

// ownDaemonWord is the daemon's own group: its help is ownHelp's, which names the catalog's
// daemon commands (daemon forget) beside the command line's own.
const ownDaemonWord = "daemon"

// topHelp is what outwright alone and outwright help show: how a command is written, each group
// with its everyday commands, Outwright's own, and how to see the rest.
func topHelp(w io.Writer, cat protocol.Catalog) {
	fmt.Fprintln(w, "usage: outwright <command> [what] [--option value]…")
	t := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(t)
	for _, g := range groups(cat) {
		if g.word() == ownDaemonWord {
			continue // the daemon's commands are on its own line below
		}
		// A group of one command of one word (refresh) is that command, at the top.
		if one := g.commands[0]; len(g.commands) == 1 && !strings.Contains(one.CLIPath, " ") && one.CLIPath != g.word() {
			fmt.Fprintf(t, "  %s\t%s\n", one.CLIPath, strings.TrimSuffix(firstSentence(one.Summary), "."))
			continue
		}
		var paths []string
		for _, c := range g.commands {
			if c.CLICommon {
				paths = append(paths, c.CLIPath)
			}
		}
		if len(paths) < len(g.commands) {
			paths = append(paths, "…")
		}
		fmt.Fprintf(t, "  %s\t%s\n", g.word(), strings.Join(paths, ", "))
	}
	fmt.Fprintln(t, "  daemon\tstatus, stop, restart, jobs, attach, cancel, forget")
	fmt.Fprintln(t, "  settings\tget, set")
	_ = t.Flush()
	fmt.Fprintln(w, "\noutwright <group> --help lists a group's commands, outwright <command> --help a command's options.")
	fmt.Fprintln(w, accountNote)
	fmt.Fprintln(w, "--json gives any answer as JSON; --version is this command's version.")
}

// groupHelp is a group's help: every command in it with what it does, and how to see one's options.
func groupHelp(w io.Writer, g group) {
	fmt.Fprintln(w, g.title)
	t := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	account := false
	for _, c := range g.commands {
		fmt.Fprintf(t, "  %s\t%s\n", c.CLIPath, firstSentence(c.Summary))
		for _, a := range c.CLIAliases {
			fmt.Fprintf(t, "  %s\t%s\n", a.Path, aliasSummary(c, a))
		}
		account = account || takesAccount(&c)
	}
	_ = t.Flush()
	fmt.Fprintln(w, "\noutwright <command> --help shows a command's options.")
	if account {
		fmt.Fprintln(w, accountNote)
	}
}

// ownHelp is the help of Outwright's own commands, which the top level names with the groups: the
// daemon's and the settings', which the catalog does not hold.
var ownHelp = map[string]string{
	"daemon": daemonUsage + `

  daemon status        Whether Outwright is running, and its version.
  daemon stop          Stop it. Busy, it says with what: --when-done waits until that is done,
                       --force stops it now.
  daemon restart       Stop it and start it again, with the same --when-done or --force.
  daemon jobs          What it is doing now.
  daemon attach <job>  Follow one of those jobs.
  daemon cancel <job>  Stop one of those jobs.
  daemon forget        Remove every password and key it keeps, once you say yes; stop it after.
`,
	"settings": settingsUsage + `

  settings get [setting]          Your settings with their values, or one of them.
  settings set <setting> <value>  Change a setting.
`,
}

// ownHelpAsked is which of Outwright's own commands the words ask the help of: daemon --help,
// help daemon, and the same for settings.
func ownHelpAsked(args []string) (string, bool) {
	if len(args) != 2 {
		return "", false
	}
	word := args[0]
	switch {
	case word == "help":
		word = args[1]
	case !wantsHelp(args[1:]):
		return "", false
	}
	_, own := ownHelp[word]
	return word, own
}

// wordHelp is the help of a word that names a group: the group's commands, and the command the
// word is itself, when it is one (outwright mail), with its options, which the list leaves out.
func wordHelp(w io.Writer, cat protocol.Catalog, g group, word string) {
	groupHelp(w, g)
	if at := find(cat, []string{word}); at.cmd != nil && at.path == word {
		fmt.Fprintln(w)
		commandHelp(w, at)
	}
}
