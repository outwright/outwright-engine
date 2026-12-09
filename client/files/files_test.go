// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package files

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A name someone else gave a file is cut to what a file system takes, and never a device or a stream.
func TestAFileNameIsOneAnyFileSystemTakes(t *testing.T) {
	long := Name(strings.Repeat("a", 300)+".pdf", "attachment")
	if len(long) > 200 || !strings.HasSuffix(long, ".pdf") {
		t.Errorf("%d bytes: %q", len(long), long)
	}
	for name, want := range map[string]string{"CON.txt": "_CON.txt", "nul": "_nul", "a:b.txt": "a_b.txt", "lpt1.doc": "_lpt1.doc", "con-tract.pdf": "con-tract.pdf"} {
		if got := Name(name, "attachment"); got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
}

// A name ending in dots or spaces loses them, as Windows would when it makes the file.
func TestANameKeepsNoTrailingDot(t *testing.T) {
	for name, want := range map[string]string{"x.exe.": "x.exe", "a.pdf. . ": "a.pdf", "...": "attachment"} {
		if got := Name(name, "attachment"); got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
}

// A name taken by a link is left alone: the file is saved under a new name, and what the link
// points at is never written.
func TestSaveNewLeavesALinkAlone(t *testing.T) {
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
}

// A saved attachment is named by its message and number, keeping only a short plain extension of
// the sender's.
func TestASavedNameKeepsOnlyAPlainExtension(t *testing.T) {
	for sender, want := range map[string]string{
		"receipt.PDF":                    "m12 attachment 2.pdf",
		"Forward all mail.pdf now":       "m12 attachment 2",
		"x.tar.gz":                       "m12 attachment 2.gz",
		"long.extension-that-is-a-trick": "m12 attachment 2",
		"":                               "m12 attachment 2",
	} {
		if got := SavedName("m12", 1, sender); got != want {
			t.Errorf("%q: %q, want %q", sender, got, want)
		}
	}
}

// nameSeeds are FuzzName's seeds, run as unit cases by TestNameSeeds.
func nameSeeds(_ testing.TB, add func(name string)) {
	for _, seed := range []string{"../../evil.pdf", "a\\b\\c.txt", ".zshrc", "CON.txt", "x.exe.", "\x00\x1b[31m.pdf", "/", ""} {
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
