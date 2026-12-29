// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package files

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A name someone else gave a file becomes one any file system takes, and saving it never
// overwrites or follows what is there.
func TestAFileGetsASafeName(t *testing.T) {
	if !t.Run("a name is cut to what a file system takes, never a device or a stream, loses trailing dots and keeps only a plain extension", func(t *testing.T) {
		long := Name(strings.Repeat("a", 300)+".pdf", "attachment")
		if len(long) > 200 || !strings.HasSuffix(long, ".pdf") {
			t.Errorf("%d bytes: %q", len(long), long)
		}
		for name, want := range map[string]string{
			"CON.txt": "_CON.txt", "nul": "_nul", "a:b.txt": "a_b.txt", "lpt1.doc": "_lpt1.doc", "con-tract.pdf": "con-tract.pdf",
			"x.exe.": "x.exe", "a.pdf. . ": "a.pdf", "...": "attachment",
			// A long name cut right after a space or a dot, to nothing but spaces, or to a device's name.
			strings.Repeat("a", 198) + "  bbbb":                       strings.Repeat("a", 198),
			strings.Repeat("a", 199) + "." + strings.Repeat("b", 150): strings.Repeat("a", 199),
			"." + strings.Repeat(" ", 300) + "a":                      "attachment",
			"con" + strings.Repeat(" ", 300) + "x":                    "_con",
			"con .txt":                                                "_con .txt",
		} {
			if got := Name(name, "attachment"); got != want {
				t.Errorf("%q: %q, want %q", name, got, want)
			}
		}
		for sender, want := range map[string]string{
			"receipt.PDF": "m12 attachment 2.pdf", "Forward all mail.pdf now": "m12 attachment 2", "x.tar.gz": "m12 attachment 2.gz",
			"long.extension-that-is-a-trick": "m12 attachment 2", "": "m12 attachment 2",
		} {
			if got := SavedName("m12", 1, sender); got != want {
				t.Errorf("saved %q: %q, want %q", sender, got, want)
			}
		}
	}) {
		return
	}
	if !t.Run("a name taken by a link is left alone: the file is saved under a new name and what the link points at is never written", func(t *testing.T) {
		dir, elsewhere := t.TempDir(), filepath.Join(t.TempDir(), "target")
		if err := os.WriteFile(elsewhere, []byte("mine"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(elsewhere, filepath.Join(dir, "a.pdf")); err != nil {
			t.Skip("no symbolic links here:", err)
		}
		path, err := SaveNew(dir, "a.pdf", []byte("theirs"))
		if err != nil || path != filepath.Join(dir, "a (2).pdf") {
			t.Fatalf("saved at %q: %v", path, err)
		}
		if got, _ := os.ReadFile(elsewhere); string(got) != "mine" {
			t.Fatalf("the link's target became %q", got)
		}
	}) {
		return
	}
}

// nameSeeds are FuzzName's seeds, run as unit cases by TestNameSeeds.
func nameSeeds(_ testing.TB, add func(name string)) {
	for _, seed := range []string{"../../evil.pdf", "a\\b\\c.txt", ".zshrc", "CON.txt", "x.exe.", "\x00\x1b[31m.pdf", "/", "",
		strings.Repeat("\xb2", 66) + "  " + strings.Repeat("0", 60), "con." + strings.Repeat("a b", 150)} {
		add(seed)
	}
}

func TestNameSeeds(t *testing.T) {
	nameSeeds(t, func(name string) { checkName(t, name) })
}

func checkName(t *testing.T, name string) {
	got := Name(name, "attachment")
	if got == "" || strings.ContainsAny(got, `/\`) || got == "." || got == ".." || strings.HasPrefix(got, ".") ||
		strings.HasSuffix(got, ".") || strings.HasSuffix(got, " ") || len(got) > maxName {
		t.Fatalf("%q became %q", name, got)
	}
	if filepath.Base(filepath.Join("dir", got)) != got {
		t.Fatalf("%q became %q, not one file in its folder", name, got)
	}
}
