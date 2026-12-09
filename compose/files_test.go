// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"strings"
	"testing"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/compose/storegen"
)

// mail.files lists the files of the mail it looks in from the attachments its sync listed, never
// reading a whole body to find them: a body may be many megabytes, and it looks in two hundred.
func TestFilesListReadsNoBodies(t *testing.T) {
	path := generatedStore(t, storegen.Options{Seed: 7, Messages: 2500, Accounts: 3, BodiesShare: 0.3})
	recordedDriverRegistered(t)
	h := readHarnessDriver(t, path, recordedDriver)
	recording.start()
	res, err := h.run(context.Background(), "mail.files", map[string]string{"query": ""}, "")
	statements := recording.stop()
	if err != nil {
		t.Fatal(err)
	}
	files := res.Payload.(mailcmd.FilesAnswer).Files
	if len(files) == 0 {
		t.Fatal("no file listed")
	}
	for _, f := range files {
		if f.Name != "notes.txt" || f.Size == 0 {
			t.Errorf("the file %+v", f)
		}
	}
	for _, s := range statements {
		if strings.Contains(s.query, "message_body") {
			t.Errorf("%s read a body: %s", s.method, oneLine(s.query))
		}
	}
}
