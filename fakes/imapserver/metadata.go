// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import (
	"maps"
	"slices"
	"strings"
)

// Server entries of IMAP METADATA (RFC 5464), off unless a test offers them.

// metadata is the fake's METADATA state.
type metadata struct {
	offered       bool
	refusesWrites bool
	// overAnswers answers every GETMETADATA with every entry, whatever was asked.
	overAnswers bool
	// failure answers every GETMETADATA and SETMETADATA NO with its text ("": answered).
	failure string
	entries map[string]string
}

// OfferMetadata makes the server offer METADATA (server entries) once signed in, or stop.
func (s *Server) OfferMetadata(offered bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.meta.offered = offered
}

// RefuseMetadataWrites answers every later SETMETADATA NO, as a server whose owner turned
// writes off.
func (s *Server) RefuseMetadataWrites() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.meta.refusesWrites = true
}

// OverAnswerMetadata answers every later GETMETADATA with every entry the server has, as a server
// that does not keep to the names asked (RFC 5464 answers only those).
func (s *Server) OverAnswerMetadata() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.meta.overAnswers = true
}

// FailMetadata answers every later GETMETADATA and SETMETADATA NO with text ("": answered again).
func (s *Server) FailMetadata(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.meta.failure = text
}

// ServerMetadata is the server entries the server has now.
func (s *Server) ServerMetadata() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.meta.entries)
}

// getMetadata answers `GETMETADATA [(DEPTH infinity)] "" (names)` or `… "" name`: server entries
// only.
func (s *Server) getMetadata(id int, tag string, arguments []token) {
	if s.meta.failure != "" {
		s.reply(id, tag+" NO "+s.meta.failure)
		return
	}
	rest := arguments
	deep := false
	if len(rest) > 0 && rest[0].kind == listToken {
		for _, o := range rest[0].list {
			if strings.EqualFold(o.textOr(), "infinity") {
				deep = true
			}
		}
		rest = rest[1:]
	}
	if len(rest) < 2 || rest[0].kind == listToken || rest[0].textOr() != "" {
		s.reply(id, tag+" BAD Only server entries")
		return
	}
	var names []string
	if rest[1].kind == listToken {
		for _, n := range rest[1].list {
			if text, ok := n.text(); ok {
				names = append(names, text)
			}
		}
	} else if text, ok := rest[1].text(); ok {
		names = []string{text}
	}
	found := map[string]string{}
	if s.meta.overAnswers {
		maps.Copy(found, s.meta.entries)
	}
	for _, name := range names {
		if v, ok := s.meta.entries[name]; ok {
			found[name] = v
		}
		if deep {
			prefix := name
			if !strings.HasSuffix(prefix, "/") {
				prefix += "/"
			}
			for k, v := range s.meta.entries {
				if strings.HasPrefix(k, prefix) {
					found[k] = v
				}
			}
		}
	}
	if len(found) > 0 {
		var pairs []string
		for _, k := range slices.Sorted(maps.Keys(found)) {
			pairs = append(pairs, quoted(k)+" "+quoted(found[k]))
		}
		s.reply(id, `* METADATA "" (`+strings.Join(pairs, " ")+")")
	}
	s.reply(id, tag+" OK GETMETADATA completed")
}

// setMetadata answers `SETMETADATA "" (name value …)`, NIL removing.
func (s *Server) setMetadata(id int, tag string, arguments []token) {
	if len(arguments) < 2 || arguments[0].kind == listToken || arguments[0].textOr() != "" ||
		arguments[1].kind != listToken || len(arguments[1].list)%2 != 0 {
		s.reply(id, tag+" BAD SETMETADATA needs server entries")
		return
	}
	if s.meta.failure != "" {
		s.reply(id, tag+" NO "+s.meta.failure)
		return
	}
	if s.meta.refusesWrites {
		s.reply(id, tag+" NO [METADATA NOPRIVATE] Not allowed")
		return
	}
	items := arguments[1].list
	if s.meta.entries == nil {
		s.meta.entries = map[string]string{}
	}
	for i := 0; i+1 < len(items); i += 2 {
		name, ok := items[i].text()
		if !ok {
			s.reply(id, tag+" BAD Entry names are strings")
			return
		}
		if v := items[i+1]; v.kind == atomToken && strings.EqualFold(v.atom, "NIL") {
			delete(s.meta.entries, name)
		} else {
			s.meta.entries[name] = v.textOr()
		}
	}
	s.reply(id, tag+" OK SETMETADATA completed")
}
