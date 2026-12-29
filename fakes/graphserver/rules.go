// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graphserver

import (
	"encoding/json"
	"fmt"
	"slices"
)

// The inbox rules half: me/mailFolders/inbox/messageRules (GET, POST) and
// me/mailFolders/inbox/messageRules/<id> (PATCH, DELETE), each rule's conditions.fromAddresses and
// actions.moveToFolder and actions.stopProcessingRules. DenyRules makes every one of them answer
// 403 ErrorAccessDenied, as Graph does for a token without MailboxSettings.ReadWrite.

// MessageRule is an inbox rule the fake holds. It is the fake's own type, not the adapter's: the
// adapter's tests import this package.
type MessageRule struct {
	ID, DisplayName     string
	Sequence            int
	IsEnabled           bool
	FromAddresses       []string
	MoveToFolder        string
	StopProcessingRules bool
}

type rules struct {
	held   []MessageRule
	denied bool
	// writesDenied refuses making and changing a rule; reads counts the lists asked for.
	writesDenied bool
	reads        int
}

// MessageRules is the inbox rules held, in the order made.
func (s *Server) MessageRules() []MessageRule {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]MessageRule, 0, len(s.rules.held))
	for _, r := range s.rules.held {
		r.FromAddresses = slices.Clone(r.FromAddresses)
		out = append(out, r)
	}
	return out
}

// DenyRules makes every rules call answer 403 ErrorAccessDenied.
func (s *Server) DenyRules() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rules.denied = true
}

// AllowRules takes back DenyRules: the token has the consent again.
func (s *Server) AllowRules() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rules.denied = false
}

// DenyRuleWrites makes making or changing a rule answer 403 ErrorAccessDenied, while listing and
// deleting rules work.
func (s *Server) DenyRuleWrites() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rules.writesDenied = true
}

// RuleReads is how many times the rules were listed.
func (s *Server) RuleReads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rules.reads
}

// rulesRoute answers the inbox rules calls; false for any other path.
func (s *Server) rulesRoute(r Request, parts []string) (response, bool) {
	n := len(parts)
	if (n != 4 && n != 5) || parts[0] != "me" || parts[1] != "mailFolders" || parts[2] != "inbox" || parts[3] != "messageRules" {
		return response{}, false
	}
	if s.rules.denied || s.rules.writesDenied && (r.Method == "POST" || r.Method == "PATCH") {
		return failed(Failure{Status: 403, Code: "ErrorAccessDenied"}), true
	}
	switch {
	case n == 4 && r.Method == "GET":
		s.rules.reads++
		list := []map[string]any{}
		for _, rule := range s.rules.held {
			list = append(list, ruleJSON(rule))
		}
		return ok(map[string]any{"value": list}, 200), true
	case n == 4 && r.Method == "POST":
		var rule MessageRule
		if !readRule(r.Body, &rule) {
			return status(400), true
		}
		s.counter++
		rule.ID = fmt.Sprintf("rule-%d", s.counter)
		s.rules.held = append(s.rules.held, rule)
		return ok(ruleJSON(rule), 201), true
	case n == 5 && (r.Method == "PATCH" || r.Method == "DELETE"):
		i := slices.IndexFunc(s.rules.held, func(h MessageRule) bool { return h.ID == parts[4] })
		if i < 0 {
			return status(404), true
		}
		if r.Method == "DELETE" {
			s.rules.held = slices.Delete(s.rules.held, i, i+1)
			return status(204), true
		}
		rule := s.rules.held[i]
		if !readRule(r.Body, &rule) {
			return status(400), true
		}
		s.rules.held[i] = rule
		return ok(ruleJSON(rule), 200), true
	}
	return status(405), true
}

// ruleBody is a messageRule's JSON, every field optional (a PATCH sends what changes).
type ruleBody struct {
	DisplayName *string `json:"displayName"`
	Sequence    *int    `json:"sequence"`
	IsEnabled   *bool   `json:"isEnabled"`
	Conditions  *struct {
		FromAddresses []struct {
			EmailAddress struct {
				Address string `json:"address"`
			} `json:"emailAddress"`
		} `json:"fromAddresses"`
	} `json:"conditions"`
	Actions *struct {
		MoveToFolder        *string `json:"moveToFolder"`
		StopProcessingRules *bool   `json:"stopProcessingRules"`
	} `json:"actions"`
}

// readRule sets on rule the fields body gives; false when body is not a rule.
func readRule(body []byte, rule *MessageRule) bool {
	var b ruleBody
	if json.Unmarshal(body, &b) != nil {
		return false
	}
	if b.DisplayName != nil {
		rule.DisplayName = *b.DisplayName
	}
	if b.Sequence != nil {
		rule.Sequence = *b.Sequence
	}
	if b.IsEnabled != nil {
		rule.IsEnabled = *b.IsEnabled
	}
	if b.Conditions != nil {
		rule.FromAddresses = nil
		for _, a := range b.Conditions.FromAddresses {
			rule.FromAddresses = append(rule.FromAddresses, a.EmailAddress.Address)
		}
	}
	if b.Actions != nil {
		if b.Actions.MoveToFolder != nil {
			rule.MoveToFolder = *b.Actions.MoveToFolder
		}
		if b.Actions.StopProcessingRules != nil {
			rule.StopProcessingRules = *b.Actions.StopProcessingRules
		}
	}
	return true
}

// ruleJSON is rule as Graph gives it.
func ruleJSON(rule MessageRule) map[string]any {
	from := []map[string]any{}
	for _, a := range rule.FromAddresses {
		from = append(from, map[string]any{"emailAddress": map[string]any{"address": a}})
	}
	return map[string]any{
		"id": rule.ID, "displayName": rule.DisplayName, "sequence": rule.Sequence, "isEnabled": rule.IsEnabled,
		"conditions": map[string]any{"fromAddresses": from},
		"actions":    map[string]any{"moveToFolder": rule.MoveToFolder, "stopProcessingRules": rule.StopProcessingRules},
	}
}
