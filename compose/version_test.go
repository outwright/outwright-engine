// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"bytes"
	"strings"
	"testing"
)

// outwrightd --version prints the build's version and starts nothing; any other arguments start
// the daemon.
func TestTheDaemonAnswersItsVersion(t *testing.T) {
	was := Version
	Version = "9.8.7"
	defer func() { Version = was }()
	var out bytes.Buffer
	if !printedVersion([]string{"--version"}, &out) || strings.TrimSpace(out.String()) != "outwrightd 9.8.7" {
		t.Errorf("printed %q", out.String())
	}
	if printedVersion(nil, &out) || printedVersion([]string{"--login-item", "status"}, &out) {
		t.Error("the daemon would not start")
	}
}
