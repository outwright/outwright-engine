// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graphserver

import (
	"encoding/json"
	"maps"
)

// The mailbox settings half: me/mailboxSettings/automaticRepliesSetting (GET) and
// me/mailboxSettings (PATCH with automaticRepliesSetting). DenyMailboxSettings makes both answer
// 403 ErrorAccessDenied, as Graph does for a token without MailboxSettings.ReadWrite.

type autoReplies struct {
	held   map[string]any
	denied bool
	// refuse answers a change 400 ErrorInvalidRequest.
	refuse bool
}

func (a *autoReplies) setting() map[string]any {
	if a.held == nil {
		a.held = map[string]any{"status": "disabled", "externalAudience": "all", "internalReplyMessage": "",
			"externalReplyMessage": ""}
	}
	return a.held
}

// AutomaticReplies is the automatic replies setting the fake holds.
func (s *Server) AutomaticReplies() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.autoReplies.setting())
}

// SetAutomaticReplies sets properties of the automatic replies as another app would.
func (s *Server) SetAutomaticReplies(props map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.Copy(s.autoReplies.setting(), props)
}

// DenyMailboxSettings makes every mailbox settings call answer 403 ErrorAccessDenied.
func (s *Server) DenyMailboxSettings() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.autoReplies.denied = true
}

// mailboxSettingsRoute answers the mailbox settings calls; false for any other path.
func (s *Server) mailboxSettingsRoute(r Request, parts []string) (response, bool) {
	if len(parts) < 2 || parts[0] != "me" || parts[1] != "mailboxSettings" {
		return response{}, false
	}
	if s.autoReplies.denied {
		return failed(Failure{Status: 403, Code: "ErrorAccessDenied"}), true
	}
	switch {
	case len(parts) == 3 && parts[2] == "automaticRepliesSetting" && r.Method == "GET":
		return ok(s.autoReplies.setting(), 200), true
	case len(parts) == 2 && r.Method == "PATCH" && s.autoReplies.refuse:
		return failed(Failure{Status: 400, Code: "ErrorInvalidRequest"}), true
	case len(parts) == 2 && r.Method == "PATCH":
		var body struct {
			Set map[string]any `json:"automaticRepliesSetting"`
		}
		if json.Unmarshal(r.Body, &body) != nil {
			return status(400), true
		}
		maps.Copy(s.autoReplies.setting(), body.Set)
		return ok(map[string]any{"automaticRepliesSetting": s.autoReplies.setting()}, 200), true
	}
	return status(405), true
}

// RefuseAutoReplies makes a change of the automatic replies answer 400 ErrorInvalidRequest.
func (s *Server) RefuseAutoReplies() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.autoReplies.refuse = true
}
