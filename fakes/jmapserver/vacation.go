// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmapserver

import (
	"encoding/json"
	"maps"
	"strconv"
)

// vacationCapability is JMAP Mail's vacation response (RFC 8621 §8).
const vacationCapability = "urn:ietf:params:jmap:vacationresponse"

// vacation is the account's vacation response.
type vacation struct {
	offered bool
	props   map[string]any
	state   uint64
	refuse  bool
}

func (v *vacation) held() map[string]any {
	if v.props == nil {
		v.props = map[string]any{"isEnabled": false, "fromDate": nil, "toDate": nil, "subject": nil,
			"textBody": nil, "htmlBody": nil}
	}
	return v.props
}

// Vacation is user's vacation response as the fake holds it; nil for any other user.
func (s *Server) Vacation(user string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if user != s.user {
		return nil
	}
	return maps.Clone(s.vacation.held())
}

// SetVacation sets the vacation response's properties as another app would.
func (s *Server) SetVacation(props map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.Copy(s.vacation.held(), props)
	s.vacation.state++
}

// RefuseVacation has the server refuse every VacationResponse/set from now on.
func (s *Server) RefuseVacation() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vacation.refuse = true
}

// vacationSession adds the capability and its primary account to the session.
func (s *Server) vacationSession(session map[string]any) {
	if !s.vacation.offered {
		return
	}
	if caps, ok := session["capabilities"].(map[string]any); ok {
		caps[vacationCapability] = map[string]any{}
	}
	if accounts, ok := session["accounts"].(map[string]any); ok {
		if account, ok := accounts[AccountID].(map[string]any); ok {
			if ac, ok := account["accountCapabilities"].(map[string]any); ok {
				ac[vacationCapability] = map[string]any{}
			}
		}
	}
	if primary, ok := session["primaryAccounts"].(map[string]string); ok {
		primary[vacationCapability] = AccountID
	}
}

// vacationMethod runs VacationResponse/get and /set (RFC 8621 §8).
func (s *Server) vacationMethod(req *request, name string, args map[string]json.RawMessage) (map[string]any, *methodError) {
	if !s.vacation.offered || !req.using[vacationCapability] {
		return nil, errorOf("unknownMethod")
	}
	var account string
	if json.Unmarshal(args["accountId"], &account) != nil || account != AccountID {
		return nil, errorOf("accountNotFound")
	}
	v := &s.vacation
	state := strconv.FormatUint(v.state, 10)
	switch name {
	case "VacationResponse/get":
		item := maps.Clone(v.held())
		item["id"] = "singleton"
		return map[string]any{"accountId": AccountID, "state": state, "list": []any{item}, "notFound": []string{}}, nil
	case "VacationResponse/set":
		var a struct {
			Update map[string]map[string]any `json:"update"`
		}
		if json.Unmarshal(mustJSON(args), &a) != nil {
			return nil, errorOf("invalidArguments")
		}
		updated, notUpdated := map[string]any{}, map[string]any{}
		for id, patch := range a.Update {
			switch {
			case id != "singleton":
				notUpdated[id] = setError("notFound", "")
			case v.refuse:
				notUpdated[id] = setError("forbidden", "refused by the test")
			default:
				maps.Copy(v.held(), patch)
				updated[id] = nil
				v.state++
			}
		}
		return map[string]any{"accountId": AccountID, "oldState": state, "newState": strconv.FormatUint(v.state, 10),
			"updated": updated, "notUpdated": notUpdated}, nil
	}
	return nil, errorOf("unknownMethod")
}

func mustJSON(args map[string]json.RawMessage) []byte {
	b, err := json.Marshal(args)
	if err != nil {
		return nil
	}
	return b
}
