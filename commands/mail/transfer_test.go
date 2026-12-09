// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"testing"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/commands/transfer"
	"github.com/outwright/outwright-engine/protocol"
)

func noise(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// An attachment larger than a piece comes as a download, read in pieces that join up to it; one
// that fits a piece comes inline.
func TestALargeAttachmentComesAsADownload(t *testing.T) {
	f := newFixture(t)
	file := noise(3*protocol.TransferChunk + 5)
	f.deliver(letter{subject: "Large", attachment: "large.bin", file: file})
	f.deliver(letter{subject: "Small", attachment: "small.bin", file: noise(protocol.TransferChunk)})
	f.connect()

	a, res := answer[mailcmd.AttachmentAnswer](f, "mail.attachment", map[string]string{"id": f.idOf("Large"), "index": "0"}, "")
	if a.Download == "" || a.Data != "" || a.Size != len(file) {
		t.Fatalf("answer %+v", a)
	}
	if b, _ := json.Marshal(res.Payload); len(b) >= 1<<20 {
		t.Errorf("the answer is %d octets", len(b))
	}
	var got []byte
	for len(got) < a.Size {
		piece, _ := answer[transfer.DownloadAnswer](f, "transfer.download", map[string]string{"download": a.Download, "offset": strconv.Itoa(len(got))}, "")
		data, err := base64.StdEncoding.DecodeString(piece.Data)
		if err != nil || len(data) == 0 {
			t.Fatalf("a piece: %v", err)
		}
		got = append(got, data...)
	}
	if !bytes.Equal(got, file) {
		t.Error("the download did not arrive whole")
	}

	small, _ := answer[mailcmd.AttachmentAnswer](f, "mail.attachment", map[string]string{"id": f.idOf("Small"), "index": "0"}, "")
	if small.Download != "" || len(small.Data) != base64.StdEncoding.EncodedLen(protocol.TransferChunk) {
		t.Errorf("a piece's worth came as %+v", small.Download)
	}
}

// Files given inline over a mebibyte are refused with upload_needed before anything is kept.
func TestInlineFilesOverAMebibyteNeedAnUpload(t *testing.T) {
	f := newFixture(t)
	f.connect()
	params := map[string]string{"to": "bo@example.org", "subject": "Big", "attachments": attachments(t, protocol.InlineMax/2, protocol.InlineMax/2+1), "send": "yes"}
	if _, err := f.write(params, false); code(err) != protocol.CodeUploadNeeded {
		t.Fatalf("the write: %v", err)
	}
	f.flush()
	if n := len(f.search("folder:drafts").Messages); n != 0 || len(f.smtp.Received()) != 0 {
		t.Errorf("%d drafts kept, %d sent", n, len(f.smtp.Received()))
	}
}

// A file uploaded in pieces is sent with mail.write by its upload, beside one given inline, and
// arrives intact; the write takes the upload, so it is gone after.
func TestAnUploadedFileIsSent(t *testing.T) {
	f := newFixture(t)
	f.connect()
	file := noise(2*protocol.InlineMax + 3)
	token := ""
	for offset := 0; offset < len(file); offset += protocol.TransferChunk {
		params := map[string]string{"size": strconv.Itoa(len(file)), "offset": strconv.Itoa(offset),
			"data": base64.StdEncoding.EncodeToString(file[offset:min(offset+protocol.TransferChunk, len(file))])}
		if token != "" {
			params["upload"] = token
		}
		a, _ := answer[transfer.UploadAnswer](f, "transfer.upload", params, "")
		if token == "" {
			token = a.Upload
		}
	}
	list, _ := json.Marshal([]map[string]string{
		{"name": "figures.bin", "type": "application/octet-stream", "upload": token},
		{"name": "note.txt", "type": "text/plain", "data": base64.StdEncoding.EncodeToString([]byte("see the figures"))},
	})
	f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Figures", "attachments": string(list), "send": "yes"}, false)
	f.flush()
	received := f.smtp.Received()
	if len(received) != 1 {
		t.Fatalf("%d sent", len(received))
	}
	encoded := base64.StdEncoding.EncodeToString(file)
	if !bytes.Contains(bytes.ReplaceAll(received[0].Data, []byte("\r\n"), nil), []byte(encoded)) {
		t.Error("the uploaded file did not arrive intact")
	}
	if _, err := f.transfers.Take(token); code(err) != protocol.CodeNotFound {
		t.Errorf("the upload is still held: %v", err)
	}
	// An upload no one holds is not_found, and nothing is kept.
	list, _ = json.Marshal([]map[string]string{{"name": "gone.bin", "upload": token}})
	if _, err := f.write(map[string]string{"to": "bo@example.org", "subject": "Gone", "attachments": string(list)}, false); code(err) != protocol.CodeNotFound {
		t.Errorf("a gone upload: %v", err)
	}
}
