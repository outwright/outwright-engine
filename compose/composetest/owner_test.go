// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package composetest_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/compose/composetest"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/protocol"
)

// On the owner's own connection a folder delete is never put to the alert: it is the owner's
// choice, answered with what would go, and deleting once the call carries the owner's answer.
func TestOwnerPipeMakesAFolderDeleteTheOwnersChoice(t *testing.T) {
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}} {
		imap.AddFolder(folder[0], folder[1])
	}
	imap.AddFolder("Old", "")
	d := composetest.Start(t, composetest.Options{IMAP: imap, SMTP: smtp, User: imapserver.User, Password: imapserver.Password})
	var folders struct {
		Folders []struct {
			ID   string `json:"id"`
			Path string `json:"path"`
		} `json:"folders"`
	}
	if err := json.Unmarshal(run(t, d, "mail.folders", nil).Payload, &folders); err != nil {
		t.Fatal(err)
	}
	old := ""
	for _, f := range folders.Folders {
		if f.Path == "Old" {
			old = f.ID
		}
	}
	req := protocol.CommandRequest{Command: "mail.folder_delete", Params: map[string]string{"id": old}}
	owner := d.Owner(t)
	end, err := owner.Run(context.Background(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if end.Code != protocol.CodeOwnerChoice || len(end.Payload) == 0 || end.Msg == "" {
		t.Fatalf("first call: %+v", end)
	}
	if end, err = owner.RunChosen(context.Background(), req, nil); err != nil || end.Type != protocol.TypeResult {
		t.Fatalf("chosen: %+v %v", end, err)
	}
	if n := len(d.Alert.Calls()); n != 0 {
		t.Fatalf("the alert was asked %d times", n)
	}
	d.Flush(t)
	if slices.Contains(imap.Folders(), "Old") {
		t.Fatalf("the folder is still on the server: %q", imap.Folders())
	}
}
