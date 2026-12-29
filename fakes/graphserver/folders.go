// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graphserver

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// The mail folders: listed, made, changed and removed.

// AddMailFolder adds a mail folder; its id.
func (s *Server) AddMailFolder(f MailFolder) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mailCounter++
	id := fmt.Sprintf("mailfolder-%d", s.mailCounter)
	s.mailFolders = append(s.mailFolders, heldFolder{id: id, MailFolder: f})
	return id
}

// mailFolder is the folder with id, or the well-known name.
func (s *Server) mailFolder(key string) *heldFolder {
	for i := range s.mailFolders {
		if f := &s.mailFolders[i]; f.id == key || (f.WellKnown != "" && f.WellKnown == key) {
			return f
		}
	}
	return nil
}

func (s *Server) folderObject(f *heldFolder) map[string]any {
	children := 0
	for _, o := range s.mailFolders {
		if o.Parent == f.id {
			children++
		}
	}
	parent := f.Parent
	if parent == "" {
		parent = "msgfolderroot"
	}
	total := 0
	for _, m := range s.messages {
		if m.folder == f.id {
			total++
		}
	}
	return map[string]any{"id": f.id, "displayName": f.Name, "parentFolderId": parent, "childFolderCount": children,
		"isHidden": f.Hidden, "totalItemCount": total}
}

// expandedIDs is the folder's first messages, newest first, as $expand=messages($select=id) gives
// them: at most a page of them.
func (s *Server) expandedIDs(folder string, most int) []map[string]any {
	ids := []map[string]any{}
	for i := len(s.messages) - 1; i >= 0 && len(ids) < most; i-- {
		if m := s.messages[i]; m.folder == folder {
			ids = append(ids, map[string]any{"id": m.id})
		}
	}
	return ids
}

// HoldRenames holds every folder's rename before it is carried out, until ReleaseRenames;
// HeldAnswers counts those waiting.
func (s *Server) HoldRenames() {
	s.HoldAnswers(func(r Request) bool { return r.Method == "PATCH" && strings.Contains(r.Path, "/me/mailFolders/") })
}

// ReleaseRenames carries out the renames held, and holds none after.
func (s *Server) ReleaseRenames() { s.ReleaseAnswers() }

// LoseNextRename carries out the next rename and answers 503, as a gateway may.
func (s *Server) LoseNextRename() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loseRename = true
}

// BeforeFolderRemoval runs f once, as the next rename or permanentDelete of a mail folder arrives,
// before it is served.
func (s *Server) BeforeFolderRemoval(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beforeRemoval = f
}

func (s *Server) runBeforeRemoval(r Request) {
	s.mu.Lock()
	f := s.beforeRemoval
	removes := r.Method == "PATCH" || strings.HasSuffix(r.Path, "/permanentDelete")
	if !removes || !strings.Contains(r.Path, "mailFolders/") {
		f = nil
	} else if f != nil {
		s.beforeRemoval = nil
	}
	s.mu.Unlock()
	if f != nil {
		f()
	}
}

// LagNextRenameListing has the next folder listing after a rename leave the renamed folder out, as
// a listing that has not caught up does.
func (s *Server) LagNextRenameListing() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lagRename = true
}

// TopFolders is the names of the folders at the top of the mailbox.
func (s *Server) TopFolders() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for i := range s.mailFolders {
		if f := &s.mailFolders[i]; f.Parent == "" {
			out = append(out, f.Name)
		}
	}
	return out
}

// FailFolderPurges answers the next times permanentDeletes of a folder with status.
func (s *Server) FailFolderPurges(status, times int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeStatus, s.purgeFails = status, times
}

// FoldersUnder is the names of the folders under the folder with the well-known name.
func (s *Server) FoldersUnder(wellKnown string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	parent := s.mailFolder(wellKnown)
	if parent == nil {
		return nil
	}
	var out []string
	for i := range s.mailFolders {
		if f := &s.mailFolders[i]; f.Parent == parent.id {
			out = append(out, f.Name)
		}
	}
	return out
}

// RefuseFolderPurge refuses every folder's permanentDelete from now on, as outside the global
// cloud.
func (s *Server) RefuseFolderPurge() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noPurge = true
}

func (s *Server) folderList(parent string, r Request, query map[string]string) response {
	var held []*heldFolder
	hidden := query["includeHiddenFolders"] == "true"
	for i := range s.mailFolders {
		if f := &s.mailFolders[i]; f.Parent == parent && (hidden || !f.Hidden) && f.id != s.unlisted {
			held = append(held, f)
		}
	}
	skip, _ := strconv.Atoi(query["$skip"])
	skip = min(max(skip, 0), len(held))
	size := s.mailPage(r)
	values := []map[string]any{}
	expand := query["$expand"] == "messages($select=id)"
	for _, f := range held[skip:min(len(held), skip+size)] {
		object := s.folderObject(f)
		if expand {
			object["messages"] = s.expandedIDs(f.id, size)
		}
		values = append(values, object)
	}
	body := map[string]any{"value": values}
	if skip+size >= len(held) {
		s.unlisted = "" // left out of one listing
	}
	if skip+size < len(held) {
		path := "me/mailFolders"
		if parent != "" {
			path += "/" + parent + "/childFolders"
		}
		next := fmt.Sprintf("$skip=%d", skip+size)
		if hidden {
			next += "&includeHiddenFolders=true"
		}
		if expand {
			next += "&$expand=messages($select=id)"
		}
		body["@odata.nextLink"] = s.link(path, next)
	}
	return ok(body, 200)
}

func (s *Server) folderWrite(r Request, parts []string) response {
	f := s.mailFolder(parts[2])
	if f == nil {
		return status(404)
	}
	body := objectOf(r.Body)
	switch {
	case r.Method == "PATCH" && len(parts) == 3:
		if name, ok := body["displayName"].(string); ok {
			if s.lagRename {
				s.lagRename, s.unlisted = false, f.id
			}
			if slices.ContainsFunc(s.mailFolders, func(o heldFolder) bool {
				// Exchange folds case in folder names.
				return o.id != f.id && o.Parent == f.Parent && strings.EqualFold(o.Name, name)
			}) {
				return failed(Failure{Status: 400, Code: "ErrorFolderSavePropertyError"})
			}
			f.Name = name
		}
		if s.loseRename {
			s.loseRename = false
			return status(503)
		}
		return ok(s.folderObject(f), 200)
	case r.Method == "POST" && len(parts) == 4 && parts[3] == "move":
		to, _ := body["destinationId"].(string)
		if to == "msgfolderroot" {
			f.Parent = ""
			return ok(s.folderObject(f), 201)
		}
		dest := s.mailFolder(to)
		if dest == nil {
			return status(404)
		}
		f.Parent = dest.id
		return ok(s.folderObject(f), 201)
	case r.Method == "DELETE" && len(parts) == 3:
		// A plain DELETE only moves the folder to Deleted Items.
		if bin := s.mailFolder("deleteditems"); bin != nil && bin.id != f.id {
			f.Parent = bin.id
		}
		return status(204)
	case r.Method == "POST" && len(parts) == 4 && parts[3] == "permanentDelete":
		if s.purgeFails > 0 {
			s.purgeFails--
			return failed(Failure{Status: s.purgeStatus, Code: "ErrorInternalServerError"})
		}
		if s.noPurge {
			return failed(Failure{Status: 405, Code: "ErrorInvalidRequest"})
		}
		s.removeFolder(f.id)
		return status(204)
	}
	return status(405)
}

// removeFolder takes away a folder, the folders under it and their messages.
func (s *Server) removeFolder(id string) {
	gone := map[string]bool{id: true}
	for changed := true; changed; {
		changed = false
		for _, f := range s.mailFolders {
			if !gone[f.id] && gone[f.Parent] {
				gone[f.id] = true
				changed = true
			}
		}
	}
	s.mailFolders = slices.DeleteFunc(s.mailFolders, func(f heldFolder) bool { return gone[f.id] })
	s.messages = slices.DeleteFunc(s.messages, func(m *heldMail) bool { return gone[m.folder] })
}

func (s *Server) createFolder(r Request, parent string) response {
	body := objectOf(r.Body)
	name, _ := body["displayName"].(string)
	hidden, _ := body["isHidden"].(bool)
	if name == "" {
		return failed(Failure{Status: 400, Code: "ErrorInvalidRequest"})
	}
	for _, f := range s.mailFolders {
		if f.Parent == parent && strings.EqualFold(f.Name, name) {
			return failed(Failure{Status: 409, Code: "ErrorFolderExists"})
		}
	}
	// Graph takes no folder under a hidden one.
	if above := s.mailFolder(parent); above != nil && above.Hidden {
		return failed(Failure{Status: 404, Code: "ErrorItemNotFound"})
	}
	s.mailCounter++
	id := fmt.Sprintf("mailfolder-%d", s.mailCounter)
	s.mailFolders = append(s.mailFolders, heldFolder{id: id, MailFolder: MailFolder{Name: name, Parent: parent, Hidden: hidden}})
	return ok(s.folderObject(&s.mailFolders[len(s.mailFolders)-1]), 201)
}
