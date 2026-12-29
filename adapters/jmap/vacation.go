// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"encoding/json"
	"time"
)

// vacationCapability is JMAP Mail's vacation response (RFC 8621 §8).
const vacationCapability = "urn:ietf:params:jmap:vacationresponse"

// vacationID is the one VacationResponse an account has.
const vacationID = "singleton"

// maxVacationText is the longest vacation text read.
const maxVacationText = 64 << 10

// HasVacation is whether the session offers a vacation response in an account of its own.
func (s Session) HasVacation() bool { return s.VacationAccount != "" }

// VacationResponse is the account's automatic reply (RFC 8621 §8): on, the period it runs in
// (zero: open at that end), its text, and whether the server holds an HTML version.
type VacationResponse struct {
	IsEnabled        bool
	FromDate, ToDate time.Time
	TextBody         string
	HTMLBody         bool
}

// Vacation is the account's vacation response; a session without one is ErrNotFound.
func (c *Client) Vacation(ctx context.Context) (VacationResponse, error) {
	if !c.session.HasVacation() {
		return VacationResponse{}, ErrNotFound
	}
	responses, err := c.callUsing(ctx, vacationCapability, []invocation{{name: "VacationResponse/get", id: "0",
		args: c.vacationArgs(map[string]any{"ids": []string{vacationID}})}})
	if err != nil {
		return VacationResponse{}, err
	}
	raw, err := result(responses, "0", "VacationResponse/get")
	if err != nil {
		return VacationResponse{}, err
	}
	return readVacation(raw)
}

// SetVacation sets the vacation response to v: on, and its period; with message also its text,
// and its HTML version taken away. A refusal is a *MethodError with the SetError's type.
func (c *Client) SetVacation(ctx context.Context, v VacationResponse, message bool) error {
	if !c.session.HasVacation() {
		return ErrNotFound
	}
	date := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return t.UTC().Format(time.RFC3339)
	}
	patch := map[string]any{"isEnabled": v.IsEnabled, "fromDate": date(v.FromDate), "toDate": date(v.ToDate)}
	if message {
		patch["textBody"], patch["htmlBody"] = v.TextBody, nil
	}
	responses, err := c.callUsing(ctx, vacationCapability, []invocation{{name: "VacationResponse/set", id: "0",
		args: c.vacationArgs(map[string]any{"update": map[string]any{vacationID: patch}})}})
	if err != nil {
		return err
	}
	raw, err := result(responses, "0", "VacationResponse/set")
	if err != nil {
		return err
	}
	return readSieveSet(raw, vacationID)
}

// vacationArgs are a method's arguments with the vacation response's account id.
func (c *Client) vacationArgs(fields map[string]any) json.RawMessage {
	fields["accountId"] = c.session.VacationAccount
	b, err := json.Marshal(fields)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

// readVacation is VacationResponse/get's singleton; a list without it is ErrMalformed. A date
// that is not one is read as none.
func readVacation(raw []byte) (VacationResponse, error) {
	var r struct {
		List []json.RawMessage `json:"list"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return VacationResponse{}, ErrMalformed
	}
	for _, item := range r.List {
		var v struct {
			ID        string          `json:"id"`
			IsEnabled bool            `json:"isEnabled"`
			FromDate  *string         `json:"fromDate"`
			ToDate    *string         `json:"toDate"`
			TextBody  *string         `json:"textBody"`
			HTMLBody  json.RawMessage `json:"htmlBody"`
		}
		if json.Unmarshal(item, &v) != nil || v.ID != vacationID {
			continue
		}
		out := VacationResponse{IsEnabled: v.IsEnabled, FromDate: utcDate(v.FromDate), ToDate: utcDate(v.ToDate)}
		if v.TextBody != nil {
			out.TextBody = clip(*v.TextBody, maxVacationText)
		}
		out.HTMLBody = len(v.HTMLBody) > 0 && string(v.HTMLBody) != "null"
		return out, nil
	}
	return VacationResponse{}, ErrMalformed
}

// utcDate is a UTCDate (RFC 8620 §1.4) as a time, zero for none or one that is not a date.
func utcDate(s *string) time.Time {
	if s == nil {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, *s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}
