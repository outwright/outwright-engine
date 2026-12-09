// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graphserver

import "slices"

// photos is contact photos, kept apart from the contacts as Graph keeps them:
// me/contacts/<id>/photo/$value.
type photos struct {
	photo          map[string][]byte
	photoFailures  []int
	editAfterPhoto *[2]string
	malformAfter   bool
	malformPending bool
}

// SetPhoto gives a contact a photo, as another client would.
func (s *Server) SetPhoto(id string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.photo == nil {
		s.photo = map[string][]byte{}
	}
	s.photo[id] = slices.Clone(data)
}

// FailNextPhoto makes the next photo upload answer status, before normal service (several queue
// up).
func (s *Server) FailNextPhoto(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.photoFailures = append(s.photoFailures, status)
}

// EditAfterNextPhoto has another client change the contact's key right after the next photo
// upload.
func (s *Server) EditAfterNextPhoto(key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.editAfterPhoto = &[2]string{key, value}
}

// MalformNextReadAfterPhoto makes the contact read right after the next photo upload come back
// as no contact.
func (s *Server) MalformNextReadAfterPhoto() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.malformAfter = true
}

// Photo is the contact's photo; false when it has none.
func (s *Server) Photo(id string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.photo[id]
	return slices.Clone(p), ok
}

// photoRoute is the answer to a photo request; false for any other.
func (s *Server) photoRoute(r Request, parts []string) (response, bool) {
	if s.malformPending && r.Method == "GET" && len(parts) == 3 && parts[1] == "contacts" {
		s.malformPending = false
		return response{status: 200, body: []byte("{}")}, true
	}
	if len(parts) != 5 || parts[0] != "me" || parts[1] != "contacts" || parts[3] != "photo" || parts[4] != "$value" {
		return response{}, false
	}
	id := parts[2]
	switch r.Method {
	case "GET":
		p, ok := s.photo[id]
		if !ok {
			return status(404), true
		}
		return response{status: 200, body: p, header: map[string]string{"Content-Type": "image/jpeg"}}, true
	case "PUT":
		if len(s.photoFailures) > 0 {
			code := s.photoFailures[0]
			s.photoFailures = s.photoFailures[1:]
			return status(code), true
		}
		c := s.contact(id)
		if c == nil {
			return status(404), true
		}
		if s.photo == nil {
			s.photo = map[string][]byte{}
		}
		s.photo[id] = slices.Clone(r.Body)
		// Graph moves the contact's ETag with its photo.
		c.version++
		if e := s.editAfterPhoto; e != nil {
			s.editAfterPhoto = nil
			c.json[e[0]] = e[1]
			c.version++
		}
		if s.malformAfter {
			s.malformAfter, s.malformPending = false, true
		}
		return status(200), true
	}
	return status(405), true
}
