// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/protocol"
)

// docRow is a command as the protocol document lists it: its class, what the class column adds,
// and whether it sits in a section of the full build's commands.
type docRow struct {
	class        protocol.Class
	notForAgents bool
	cli          bool
	noCLIPath    bool
	full         bool
}

// documentRows reads the command tables of the protocol document, which lives with the
// repository's other documents and not in this module: the engine published on its own skips.
func documentRows(t *testing.T) map[string]docRow {
	t.Helper()
	text, err := os.ReadFile(filepath.Join("..", "..", "docs", "architecture", "protocol.md"))
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("the protocol document is not here")
	}
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]docRow{}
	full, inTable := false, false
	for line := range strings.Lines(string(text)) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			full = strings.Contains(line, "(the full build")
			inTable = false
			continue
		}
		if !strings.HasPrefix(line, "|") {
			inTable = false
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if len(cells) >= 2 && cells[0] == "Command" && cells[1] == "Class" {
			inTable = true
			continue
		}
		name, quoted := strings.CutPrefix(cells[0], "`")
		if !inTable || !quoted || len(cells) < 2 {
			continue
		}
		name = strings.TrimSuffix(name, "`")
		if _, twice := rows[name]; twice {
			t.Errorf("the document lists %s twice", name)
		}
		marks := strings.Split(cells[1], ",")
		row := docRow{class: protocol.Class(strings.TrimSpace(marks[0])), full: full}
		for _, m := range marks[1:] {
			switch strings.TrimSpace(m) {
			case "not for agents":
				row.notForAgents = true
			case "the CLI's too":
				row.cli = true
			case "no CLI path":
				row.noCLIPath = true
			default:
				t.Errorf("%s: the class column's %q is not a mark the document uses", name, strings.TrimSpace(m))
			}
		}
		rows[name] = row
	}
	if len(rows) == 0 {
		t.Fatal("the document has no command table")
	}
	return rows
}

// The protocol document is what a second client is written from: every command of the open
// build's catalog is in its tables with its class, and every command it lists outside the full
// build's sections is in the catalog. Its wording is free; its names and classes are not.
func TestTheDocumentListsTheOpenCatalog(t *testing.T) {
	rows := documentRows(t)
	cat := compose.Registry("", "open", nil, nil, nil, nil, nil, nil).Catalog("open")
	inCatalog := map[string]bool{}
	for _, c := range cat.Commands {
		inCatalog[c.Name] = true
		row, ok := rows[c.Name]
		switch {
		case !ok:
			t.Errorf("%s (%s) is in the catalog and not in the document", c.Name, c.Class)
			continue
		case row.full:
			t.Errorf("%s is in the open catalog, and the document lists it with the full build's", c.Name)
		}
		if row.class != c.Class {
			t.Errorf("%s: the document says %s, the catalog %s", c.Name, row.class, c.Class)
		}
		if row.notForAgents != c.NotForAgents {
			t.Errorf("%s: not for agents is %v in the document, %v in the catalog", c.Name, row.notForAgents, c.NotForAgents)
		}
		if row.cli != c.CLI {
			t.Errorf("%s: the CLI's too is %v in the document, %v in the catalog", c.Name, row.cli, c.CLI)
		}
		if row.noCLIPath != (c.CLIPath == "") {
			t.Errorf("%s: no CLI path is %v in the document, %v in the catalog", c.Name, row.noCLIPath, c.CLIPath == "")
		}
	}
	for name, row := range rows {
		if !row.full && !inCatalog[name] {
			t.Errorf("%s is in the document and not in the open catalog", name)
		}
	}
}
