// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// ruleTime is the longest setting a standing rule may take.
const ruleTime = 10 * time.Second

// The gate's standing rules for a class of an account.
const (
	RuleAsk    = "ask"
	RuleAlways = "always"
	RuleDrafts = "drafts"
	RuleNever  = "never"
)

var (
	rules       = []string{RuleAsk, RuleAlways, RuleDrafts, RuleNever}
	ruleClasses = []string{"send", "delete"}
)

// Rule is the standing rule for an account's class; ask when none is set.
func (s *Store) Rule(account, class string) (string, error) {
	var r string
	err := s.db.QueryRow(`SELECT rule FROM gate_rules WHERE account = ? AND class = ?`, account, class).Scan(&r)
	if errors.Is(err, sql.ErrNoRows) {
		return RuleAsk, nil
	}
	if err != nil {
		return "", fmt.Errorf("store: rule: %w", err)
	}
	return r, nil
}

// SetRule sets an account's standing rule for send or delete.
func (s *Store) SetRule(account, class, rule string) error {
	if !slices.Contains(rules, rule) {
		return fmt.Errorf("store: no rule %q", rule)
	}
	if !slices.Contains(ruleClasses, class) {
		return fmt.Errorf("store: class %q has no standing rule", class)
	}
	ctx, cancel := context.WithTimeout(context.Background(), ruleTime)
	defer cancel()
	_, err := s.exec(ctx, `INSERT INTO gate_rules (account, class, rule) VALUES (?, ?, ?)
		ON CONFLICT (account, class) DO UPDATE SET rule = excluded.rule`, account, class, rule)
	if err != nil {
		return fmt.Errorf("store: set rule: %w", err)
	}
	return nil
}
