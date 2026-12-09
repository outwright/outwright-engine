// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"fmt"
	"slices"

	"github.com/outwright/outwright-engine/protocol"
)

// Unexplained is what the command line cannot explain to a person in a catalog: a command it
// offers without a summary, a word or option without help saying what to write, an alias that
// fixes params without a summary of its own, and a group with no command marked as an everyday
// one to name when outwright is run alone. Empty when every command explains itself.
func Unexplained(cat protocol.Catalog) []string {
	var out []string
	for _, c := range cat.Commands {
		if c.CLIPath == "" {
			continue
		}
		if c.Summary == "" {
			out = append(out, fmt.Sprintf("outwright %s (%s): no summary", c.CLIPath, c.Name))
		}
		for _, p := range c.Params {
			if !p.CLIHidden && p.Help == "" {
				out = append(out, fmt.Sprintf("outwright %s (%s): %s has no help", c.CLIPath, c.Name, optionName(p)))
			}
		}
		for _, a := range c.CLIAliases {
			if len(a.Params) > 0 && a.Summary == "" {
				out = append(out, fmt.Sprintf("outwright %s (%s): an alias with no summary of its own", a.Path, c.Name))
			}
		}
	}
	for _, g := range groups(cat) {
		if g.word() == ownDaemonWord {
			continue // named on the daemon's own line
		}
		if !slices.ContainsFunc(g.commands, func(c protocol.Command) bool { return c.CLICommon }) {
			out = append(out, fmt.Sprintf("group %s: no everyday command (cli_common)", g.title))
		}
	}
	return out
}
