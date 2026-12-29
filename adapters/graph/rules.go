// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
)

const (
	// rulesPath is the Inbox's rules.
	rulesPath = "me/mailFolders/inbox/messageRules"
	// maxRules is the most rules read from the Inbox.
	maxRules = 512
	// maxRuleAddresses is the most sender addresses read from one rule.
	maxRuleAddresses = 4096
	// maxRuleAddress is the longest sender address kept (an addr-spec is at most 254 bytes); a
	// longer one is no address and is left out.
	maxRuleAddress = 320
)

// MessageRule is an inbox rule: mail from any of FromAddresses moves to the folder MoveToFolder
// (an id), and StopProcessingRules keeps later rules from acting on it. A rule made or changed
// here is enabled.
type MessageRule struct {
	ID, DisplayName     string
	Sequence            int
	FromAddresses       []string
	MoveToFolder        string
	StopProcessingRules bool
}

// ErrAccessDenied is a 403 with the code ErrorAccessDenied: the token lacks the consent the call
// needs (MailboxSettings.ReadWrite for the rules).
var ErrAccessDenied = &Error{Kind: KindForbidden, Code: "ErrorAccessDenied"}

// MessageRules is the Inbox's rules.
func (c *Client) MessageRules(ctx context.Context) ([]MessageRule, error) {
	data, err := c.call(ctx, http.MethodGet, rulesPath, nil)
	if err != nil {
		return nil, err
	}
	return parseRules(data)
}

// CreateMessageRule makes the rule r; the rule as made, with its id.
func (c *Client) CreateMessageRule(ctx context.Context, r MessageRule) (MessageRule, error) {
	data, err := c.call(ctx, http.MethodPost, rulesPath, ruleBody(r))
	if err != nil {
		return MessageRule{}, err
	}
	var w wireRule
	if json.Unmarshal(data, &w) != nil {
		return MessageRule{}, fail(KindMalformed)
	}
	return w.rule()
}

// UpdateMessageRule changes the rule r.ID to r.
func (c *Client) UpdateMessageRule(ctx context.Context, r MessageRule) error {
	_, err := c.call(ctx, http.MethodPatch, rulesPath+"/"+segment(r.ID), ruleBody(r))
	return err
}

// DeleteMessageRule deletes the rule.
func (c *Client) DeleteMessageRule(ctx context.Context, id string) error {
	_, err := c.call(ctx, http.MethodDelete, rulesPath+"/"+segment(id), nil)
	return err
}

// ruleBody is r as Graph's messageRule, enabled.
func ruleBody(r MessageRule) map[string]any {
	from := make([]map[string]any, 0, len(r.FromAddresses))
	for _, a := range r.FromAddresses {
		from = append(from, map[string]any{"emailAddress": map[string]any{"address": stripLine(a)}})
	}
	return map[string]any{
		"displayName": stripLine(r.DisplayName), "sequence": r.Sequence, "isEnabled": true,
		"conditions": map[string]any{"fromAddresses": from},
		"actions":    map[string]any{"moveToFolder": r.MoveToFolder, "stopProcessingRules": r.StopProcessingRules},
	}
}

// wireRule is a messageRule as Graph gives it.
type wireRule struct {
	ID          json.RawMessage `json:"id"`
	DisplayName string          `json:"displayName"`
	Sequence    int             `json:"sequence"`
	Conditions  struct {
		FromAddresses []struct {
			EmailAddress struct {
				Address string `json:"address"`
			} `json:"emailAddress"`
		} `json:"fromAddresses"`
	} `json:"conditions"`
	Actions struct {
		MoveToFolder        string `json:"moveToFolder"`
		StopProcessingRules bool   `json:"stopProcessingRules"`
	} `json:"actions"`
}

// rule is w checked: an id, at most maxRuleAddresses senders, none longer than maxRuleAddress.
func (w wireRule) rule() (MessageRule, error) {
	var raw any
	if json.Unmarshal(w.ID, &raw) != nil {
		return MessageRule{}, fail(KindMalformed)
	}
	id, ok := idString(raw)
	if !ok {
		return MessageRule{}, fail(KindMalformed)
	}
	if len(w.Conditions.FromAddresses) > maxRuleAddresses {
		return MessageRule{}, fail(KindTooLarge)
	}
	r := MessageRule{ID: id, DisplayName: prefix(w.DisplayName, maxFolderName), Sequence: w.Sequence,
		MoveToFolder: prefix(w.Actions.MoveToFolder, maxID), StopProcessingRules: w.Actions.StopProcessingRules}
	for _, a := range w.Conditions.FromAddresses {
		if address := strings.TrimSpace(a.EmailAddress.Address); address != "" && len(address) <= maxRuleAddress {
			r.FromAddresses = append(r.FromAddresses, address)
		}
	}
	return r, nil
}

// parseRules is a rules listing's rules, at most maxRules.
func parseRules(data []byte) ([]MessageRule, error) {
	var answer struct {
		Value []wireRule `json:"value"`
	}
	if json.Unmarshal(data, &answer) != nil {
		return nil, fail(KindMalformed)
	}
	if len(answer.Value) > maxRules {
		return nil, fail(KindTooLarge)
	}
	rules := make([]MessageRule, 0, len(answer.Value))
	for _, w := range answer.Value {
		r, err := w.rule()
		if err != nil {
			return nil, err
		}
		rules = append(rules, r)
	}
	return rules, nil
}
