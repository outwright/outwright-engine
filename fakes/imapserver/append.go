// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

// OnAppend runs handler for every APPEND after the message is stored and before it is answered,
// with the folder and the message: a server's push script sees appends that way. The handler
// runs without the server's lock and may call the server.
func (s *Server) OnAppend(handler func(path string, data []byte)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendHandlers = append(s.appendHandlers, handler)
}

// OnLogin runs handler for every LOGIN the server takes, before it is answered: a test does what
// happens elsewhere while a sign-in is being tried. The handler runs without the server's lock and
// may call the server.
func (s *Server) OnLogin(handler func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loginHandlers = append(s.loginHandlers, handler)
}
