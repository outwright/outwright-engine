// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package store

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// Whatever words a search is given, it never fails or panics, a page is at most its limit, and
// beside a word of its own a word of no letter or digit changes nothing it finds.
func FuzzSearchText(f *testing.F) {
	for _, text := range []string{"faktura", "to:a", "faktura:q", "quokka …", "… --", "to:owner2@example.org", `"a" b*`,
		"ö", "a:b:c:d", "\x00", "NEAR(a b)", "faktura OR", "-x", "a.b", ""} {
		f.Add(text)
	}
	s, err := OpenWith(filepath.Join(f.TempDir(), "outwright.db"), OpenOptions{Conns: 1})
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = s.Close() })
	s.searchRare = 2
	a := makeAccount("Anna", "anna@example.org", 0)
	if err := s.SaveAccount(ctx, a); err != nil {
		f.Fatal(err)
	}
	if err := s.ReplaceFolders(ctx, a.ID, standardFolders(a.ID)); err != nil {
		f.Fatal(err)
	}
	folders, err := s.Folders(ctx, a.ID)
	if err != nil || len(folders) == 0 {
		f.Fatal(folders, err)
	}
	rows := []model.MessageRow{msg{uid: 1, subject: "Faktura quokka"}.row(), msg{uid: 2, subject: "to:a meeting"}.row(),
		msg{uid: 3, subject: "Faktura nummer 3", to: []string{"owner2@example.org"}}.row()}
	if _, err := s.UpsertMessages(ctx, folders[0].ID, rows); err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, text string) {
		fx := &fixture{t: t, s: s}
		got, err := fx.s.FindMail(ctx, MailSearch{Text: text}, Cursor{}, 2)
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}
		if len(got) > 2 {
			t.Fatalf("%q: a page of %d", text, len(got))
		}
		if len(queryWords(text)) == 0 {
			return
		}
		more, err := fx.s.FindMail(ctx, MailSearch{Text: text + " … --"}, Cursor{}, 2)
		if err != nil {
			t.Fatalf("%q with words of no letter: %v", text, err)
		}
		if !slices.Equal(ids(got), ids(more)) {
			t.Fatalf("%q found %v, and with words of no letter %v", text, ids(got), ids(more))
		}
	})
}
