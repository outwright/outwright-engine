// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
)

// The folder commands of Tests/OutwrightIMAPTests/FolderCommandTests.swift: each takes the wire
// path a LIST gave (modified UTF-7), never a display name.

func pathsOn(t *testing.T, c *Client) []string {
	t.Helper()
	folders, err := c.ListFolders(bg)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range folders {
		paths = append(paths, f.Path)
	}
	slices.Sort(paths)
	return paths
}

func TestANonASCIINameIsEncodedOnce(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	c := signedIn(t, s)
	if err := c.CreatePath(bg, EncodeUTF7("Ränta")); err != nil {
		t.Fatal(err)
	}
	if got := pathsOn(t, c); !slices.Contains(got, "R&AOQ-nta") {
		t.Fatalf("paths %q, want R&AOQ-nta once encoded", got)
	}
}

func TestCreateOfAnExistingFolderIsDone(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AddFolder("Kvitton", "")
	c := signedIn(t, s)
	if err := c.CreatePath(bg, "Kvitton"); err != nil {
		t.Fatalf("an existing folder: %v", err)
	}
}

func TestRenameMovesTheSubtree(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AddFolder("Work", "")
	s.AddFolder("Work/2026", "")
	c := signedIn(t, s)
	if err := c.Rename(bg, "Work", "Jobs"); err != nil {
		t.Fatal(err)
	}
	if got, want := pathsOn(t, c), []string{"INBOX", "Jobs", "Jobs/2026"}; !slices.Equal(got, want) {
		t.Fatalf("paths %q, want %q", got, want)
	}
}

func TestDeleteRefusesAFolderWithChildren(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AddFolder("Work", "")
	s.AddFolder("Work/2026", "")
	c := signedIn(t, s)
	if err := c.Delete(bg, "Work"); err == nil {
		t.Fatal("a folder with a subfolder was deleted")
	}
	if err := c.Delete(bg, "Work/2026"); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(bg, "Work"); err != nil {
		t.Fatal(err)
	}
	if got := pathsOn(t, c); !slices.Equal(got, []string{"INBOX"}) {
		t.Fatalf("paths %q", got)
	}
}

func TestDeleteOfAMissingFolderIsDone(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	c := signedIn(t, s)
	if err := c.Delete(bg, "Gone"); err != nil {
		t.Fatalf("a folder another client deleted: %v", err)
	}
}

func TestSubscriptionsFollowTheCommands(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AddFolder("Work", "")
	c := signedIn(t, s)
	if err := c.Subscribe(bg, "Work"); err != nil {
		t.Fatal(err)
	}
	if got := s.Subscribed(); !slices.Contains(got, "Work") {
		t.Fatalf("subscribed %q", got)
	}
	if err := c.Unsubscribe(bg, "Work"); err != nil {
		t.Fatal(err)
	}
	if got := s.Subscribed(); slices.Contains(got, "Work") {
		t.Fatalf("still subscribed %q", got)
	}
}

func TestMessageCountReadsStatus(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AddFolder("Work", "")
	for range 3 {
		s.Deliver(message("w"), "Work")
	}
	c := signedIn(t, s)
	n, err := c.MessageCount(bg, "Work")
	if err != nil || n != 3 {
		t.Fatalf("count %d, %v", n, err)
	}
}

func TestListUnderListsTheSubtree(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	for _, p := range []string{"Work", "Work/2026", "Work/2026/Q1", "Workshop"} {
		s.AddFolder(p, "")
	}
	c := signedIn(t, s)
	folders, err := c.ListUnder(bg, "Work", "/")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range folders {
		paths = append(paths, f.Path)
	}
	slices.Sort(paths)
	if want := []string{"Work", "Work/2026", "Work/2026/Q1"}; !slices.Equal(paths, want) {
		t.Fatalf("paths %q, want %q", paths, want)
	}
}

func TestRefuseRefusesTheGivenTimes(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AddFolder("Work", "")
	s.Refuse("RENAME", "Work", "NO [CANNOT]", 1)
	c := signedIn(t, s)
	if err := c.Rename(bg, "Work", "Jobs"); err == nil || kindOf(err) != KindNo {
		t.Fatalf("the first rename: %v", err)
	}
	if err := c.Rename(bg, "Work", "Jobs"); err != nil {
		t.Fatalf("the second rename: %v", err)
	}
}
