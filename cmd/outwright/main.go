// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Command outwright is the open build's command line: the daemon's commands as subcommands.
package main

import (
	"os"

	"github.com/outwright/outwright-engine/client/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
