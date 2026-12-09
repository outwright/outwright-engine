// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/commands/transfer"
	"github.com/outwright/outwright-engine/protocol"
	setupservice "github.com/outwright/outwright-engine/services/setup"
)

// bigPart is a part holding size octets of noise; in a file it takes a third more (base64).
type bigPart struct {
	name    string
	content []byte
	got     []byte
}

func newBigPart(t *testing.T, name string, size int) *bigPart {
	t.Helper()
	noise := make([]byte, size*3/4)
	_, _ = rand.Read(noise)
	content, err := json.Marshal(map[string]string{"noise": base64.StdEncoding.EncodeToString(noise)})
	if err != nil {
		t.Fatal(err)
	}
	return &bigPart{name: name, content: content}
}

func (p *bigPart) Name() string                                                  { return p.name }
func (p *bigPart) Title() string                                                 { return "Noise" }
func (p *bigPart) Version() int                                                  { return 1 }
func (p *bigPart) Export(context.Context) ([]byte, error)                        { return p.content, nil }
func (p *bigPart) Summary([]byte) ([]setupservice.Item, error)                   { return nil, nil }
func (p *bigPart) Items(context.Context) []setupservice.Item                     { return nil }
func (p *bigPart) Differences(context.Context, []byte) []setupservice.Difference { return nil }
func (p *bigPart) Import(_ context.Context, content []byte, _ int, _ setupservice.Choices) setupservice.Report {
	p.got = bytes.Clone(content)
	return setupservice.Report{}
}

func bigExchange(parts ...setupservice.Part) *setupservice.Exchange {
	r := &setupservice.Registry{}
	for _, p := range parts {
		r.Register(p)
	}
	return &setupservice.Exchange{Parts: r, Device: "Test Mac"}
}

// upload sends file to transfer.upload in pieces of at most protocol.TransferChunk, answering the
// upload it is.
func upload(t *testing.T, d Deps, file []byte) string {
	t.Helper()
	token := ""
	for offset := 0; offset < len(file); offset += protocol.TransferChunk {
		params := map[string]string{"size": strconv.Itoa(len(file)), "offset": strconv.Itoa(offset),
			"data": base64.StdEncoding.EncodeToString(file[offset:min(offset+protocol.TransferChunk, len(file))])}
		if token != "" {
			params["upload"] = token
		}
		res, err := run(t, d, "transfer.upload", params, context.Background(), agent{})
		if err != nil {
			t.Fatal(err)
		}
		var answer struct {
			Upload string `json:"upload"`
		}
		b, _ := json.Marshal(res.Payload)
		if err := json.Unmarshal(b, &answer); err != nil || (token == "") != (answer.Upload != "") {
			t.Fatalf("%s %v", b, err)
		}
		if token == "" {
			token = answer.Upload
		}
	}
	return token
}

// A setup near the format's largest goes out and comes in in pieces, none of them a message
// over 1 MiB, and arrives whole.
func TestALargeSetupMovesInPieces(t *testing.T) {
	from := Deps{Exchange: bigExchange(newBigPart(t, "a", 9<<19), newBigPart(t, "b", 9<<19)), Transfers: transfer.New()}
	res, err := run(t, from, "setup.export", map[string]string{"passphrase": "abacus-abdomen-abdominal-abide-abiding-ability"},
		context.Background(), &owner{})
	if err != nil {
		t.Fatal(err)
	}
	var e exported
	b, _ := json.Marshal(res.Payload)
	if err := json.Unmarshal(b, &e); err != nil || e.Size < 12<<20 {
		t.Fatalf("%s %v", b, err)
	}
	file := download(t, from, e)
	if len(file) != e.Size {
		t.Fatalf("downloaded %d of %d", len(file), e.Size)
	}
	// Read to its end, the download is gone.
	if _, err := run(t, from, "transfer.download", map[string]string{"download": e.Download, "offset": "0"},
		context.Background(), agent{}); err == nil {
		t.Error("the download is still there")
	}

	a, bb := newBigPart(t, "a", 0), newBigPart(t, "b", 0)
	to := Deps{Exchange: bigExchange(a, bb), Transfers: transfer.New()}
	token := upload(t, to, file)
	if _, err := run(t, to, "setup.import", map[string]string{"upload": token,
		"passphrase": "abacus-abdomen-abdominal-abide-abiding-ability"}, context.Background(), &owner{}); err != nil {
		t.Fatal(err)
	}
	src := from.Exchange.Parts.Parts()
	if !bytes.Equal(a.got, src[0].(*bigPart).content) || !bytes.Equal(bb.got, src[1].(*bigPart).content) {
		t.Error("the parts did not arrive whole")
	}
}

// An upload over the format's largest, out of order, or unknown is refused; so is a file given
// whole that is over one piece.
func TestAnUploadOutOfBoundsIsRefused(t *testing.T) {
	d := Deps{Exchange: bigExchange(), Transfers: transfer.New()}
	piece := base64.StdEncoding.EncodeToString([]byte("abc"))
	over := upload(t, d, make([]byte, protocol.SetupMaxFile+1))
	if _, err := run(t, d, "setup.import", map[string]string{"upload": over, "passphrase": "x"},
		context.Background(), &owner{}); !isCode(err, protocol.CodeTooLarge) {
		t.Errorf("over the largest: %v", err)
	}
	token := upload(t, d, []byte("ab"))
	if _, err := run(t, d, "transfer.upload", map[string]string{"upload": token, "size": "2", "offset": "0", "data": piece},
		context.Background(), agent{}); err == nil {
		t.Error("a piece past the size was taken")
	}
	if _, err := run(t, d, "setup.import", map[string]string{"upload": "nonsense", "passphrase": "x"},
		context.Background(), &owner{}); err == nil {
		t.Error("an unknown upload was taken")
	}
	whole := base64.StdEncoding.EncodeToString(make([]byte, protocol.TransferChunk+1))
	if _, err := run(t, d, "setup.import", map[string]string{"data": whole, "passphrase": "x"},
		context.Background(), &owner{}); !isCode(err, protocol.CodeTooLarge) {
		t.Errorf("a whole file over a piece: %v", err)
	}
}

func isCode(err error, code string) bool {
	var f *commands.Failure
	return errors.As(err, &f) && f.Code == code
}
