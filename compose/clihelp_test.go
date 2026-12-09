// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"testing"

	"github.com/outwright/outwright-engine/client/cli"
)

// Every command the command line offers says what it does, and every word or option a person
// gives it says what to write: the help and a missing value's message are made from these.
func TestEveryCommandLineCommandSaysWhatToWrite(t *testing.T) {
	cat := Registry("", "open", nil, nil, nil, nil, nil, nil).Catalog("open")
	for _, fault := range cli.Unexplained(cat) {
		t.Error(fault)
	}
}
