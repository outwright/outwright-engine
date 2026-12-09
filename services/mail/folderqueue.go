// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"strings"

	"github.com/outwright/outwright-engine/model"
)

// The owner's folder changes still waiting for the server, read over what the server lists, so a
// sync never undoes one that hasn't reached the server yet (Sources/OutwrightSync/FolderQueue.swift).

// project is listed as it will be once queued (the account's changes, oldest first) has run:
// renamed paths rewritten, deleted folders left out, folders made here kept. A rewritten folder
// takes what the store knows of it at its new path (its UIDVALIDITY, name and favourite mark).
func project(listed, known []model.Folder, queued []model.Action) []model.Folder {
	result := append([]model.Folder(nil), listed...)
	byPath := map[string]model.Folder{}
	for _, f := range known {
		if _, ok := byPath[f.Path]; !ok {
			byPath[f.Path] = f
		}
	}
	for _, a := range queued {
		switch a.Kind {
		case model.ActionRenameFolder:
			for i, f := range result {
				rest, ok := remainder(f.Path, a.From, f.Delimiter)
				if !ok {
					continue
				}
				moved := f
				moved.Path = a.To + rest
				if held, ok := byPath[moved.Path]; ok {
					moved.Name, moved.UIDValidity, moved.IsFavorite = held.Name, held.UIDValidity, held.IsFavorite
				}
				result[i] = moved
			}
		case model.ActionDeleteFolder:
			kept := result[:0]
			for _, f := range result {
				gone := false
				for _, p := range a.Paths {
					if _, ok := remainder(f.Path, p.Path, f.Delimiter); ok {
						gone = true
						break
					}
				}
				if !gone {
					kept = append(kept, f)
				}
			}
			result = kept
		case model.ActionCreateFolder:
			for _, made := range known {
				if made.ID != a.Folder {
					continue
				}
				listedThere := false
				for _, f := range result {
					listedThere = listedThere || f.Path == made.Path
				}
				if !listedThere {
					kept := made
					kept.ID = 0
					result = append(result, kept)
				}
			}
		}
	}
	return result
}

// waits is whether the server can't have the folder at its path yet: its own create, or a rename
// of it or of a folder above it, is still queued.
func waits(f model.Folder, queued []model.Action) bool {
	for _, a := range queued {
		switch a.Kind {
		case model.ActionCreateFolder:
			if a.Folder == f.ID {
				return true
			}
		case model.ActionRenameFolder:
			if _, ok := remainder(f.Path, a.To, f.Delimiter); ok {
				return true
			}
		}
	}
	return false
}

// remainder is what follows top in path when path is top or under it ("" for top itself); false
// otherwise.
func remainder(path, top, delimiter string) (string, bool) {
	if path == top {
		return "", true
	}
	if delimiter == "" || !strings.HasPrefix(path, top+delimiter) {
		return "", false
	}
	return path[len(top):], true
}
