// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/client/cli"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/setup"
)

// noisePart is a part of noise, octets of it before base64; one made empty takes what comes.
type noisePart struct {
	name    string
	content []byte
	got     []byte
}

func newNoisePart(t *testing.T, name string, octets int) *noisePart {
	t.Helper()
	p := &noisePart{name: name}
	if octets > 0 {
		noise := make([]byte, octets)
		_, _ = rand.Read(noise)
		content, err := json.Marshal(map[string]string{"noise": base64.StdEncoding.EncodeToString(noise)})
		if err != nil {
			t.Fatal(err)
		}
		p.content = content
	} else {
		p.content = []byte(`{}`)
	}
	return p
}

func (p *noisePart) Name() string                                           { return p.name }
func (p *noisePart) Title() string                                          { return "Noise" }
func (p *noisePart) Version() int                                           { return 1 }
func (p *noisePart) Export(context.Context) ([]byte, error)                 { return p.content, nil }
func (p *noisePart) Summary([]byte) ([]setup.Item, error)                   { return nil, nil }
func (p *noisePart) Items(context.Context) []setup.Item                     { return nil }
func (p *noisePart) Differences(context.Context, []byte) []setup.Difference { return nil }
func (p *noisePart) Import(_ context.Context, content []byte, _ int, _ setup.Choices) setup.Report {
	p.got = bytes.Clone(content)
	return setup.Report{}
}

var passphraseShown = regexp.MustCompile(`shown only now: (\S+)`)

// A 12 MiB setup goes from one daemon to another through the CLI: written to a file in pieces,
// read back in pieces, no message near the line a connection takes, and it arrives whole.
func TestALargeSetupGoesThroughTheCLI(t *testing.T) {
	nb := &fake.Neighbours{}
	a, b := newNoisePart(t, "noise-a", 9<<19*3/4), newNoisePart(t, "noise-b", 9<<19*3/4)
	from := newSetupDaemon(t, nb, nil, a, b)
	gotA, gotB := newNoisePart(t, "noise-a", 0), newNoisePart(t, "noise-b", 0)
	to := newSetupDaemon(t, nb, nil, gotA, gotB)
	path := filepath.Join(t.TempDir(), "large.outwright-setup")

	cliRun := func(home, input string, args ...string) (int, string) {
		t.Setenv("OUTWRIGHT_HOME", home)
		var out, errOut bytes.Buffer
		code := cli.Main(args, strings.NewReader(input), &out, &errOut)
		return code, out.String() + errOut.String()
	}
	code, shown := cliRun(from.home, "\n", "setup", "export", "--out", path)
	if code != 0 {
		t.Fatalf("export: exit %d: %s", code, shown)
	}
	if info, err := os.Stat(path); err != nil || info.Size() < 12<<20 {
		t.Fatalf("the file: %v %v", info, err)
	}
	m := passphraseShown.FindStringSubmatch(shown)
	if m == nil {
		t.Fatalf("no passphrase shown: %s", shown)
	}
	if code, shown := cliRun(to.home, m[1]+"\n", "setup", "import", path); code != 0 {
		t.Fatalf("import: exit %d: %s", code, shown)
	}
	if !bytes.Equal(gotA.got, a.content) || !bytes.Equal(gotB.got, b.content) {
		t.Error("the parts did not arrive whole")
	}
}
