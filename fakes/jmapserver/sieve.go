// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmapserver

import (
	"encoding/json"
	"slices"
	"strconv"
	"unicode/utf8"
)

// sieveCapability is JMAP for Sieve Scripts (RFC 9661).
const sieveCapability = "urn:ietf:params:jmap:sieve"

// maxSieveScripts is the most scripts the fake keeps for the account (maxNumberScripts).
const maxSieveScripts = 100

// Options are what a fake offers beyond mail.
type Options struct {
	// Sieve offers JMAP for Sieve Scripts (RFC 9661) in the account.
	Sieve bool
	// Vacation offers the vacation response (RFC 8621 §8).
	Vacation bool
}

// SieveScript is a script the account keeps, its content as uploaded.
type SieveScript struct {
	ID, Name, Content string
	Active            bool
}

type sieveScript struct {
	id, name, blobID string
	active           bool
}

// sieve is the account's Sieve scripts.
type sieve struct {
	offered bool
	scripts []*sieveScript
	state   uint64
	next    int
	// refuse, when set, is why every script is invalid (invalidSieve).
	refuse string
}

// SieveScripts is the scripts user keeps, in the order made; nil for any other user.
func (s *Server) SieveScripts(user string) []SieveScript {
	s.mu.Lock()
	defer s.mu.Unlock()
	if user != s.user {
		return nil
	}
	var out []SieveScript
	for _, sc := range s.sieve.scripts {
		out = append(out, SieveScript{ID: sc.id, Name: sc.name, Content: string(s.blobs[sc.blobID].data), Active: sc.active})
	}
	return out
}

// RefuseSieve has the server find every script invalid (invalidSieve, the reason its description)
// from now on; "" takes scripts again.
func (s *Server) RefuseSieve(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sieve.refuse = reason
}

// sieveSession adds the capability, its account capability and its primary account to the session.
func (s *Server) sieveSession(session map[string]any) {
	if !s.sieve.offered {
		return
	}
	caps, _ := session["capabilities"].(map[string]any)
	if caps != nil {
		caps[sieveCapability] = map[string]any{}
	}
	if accounts, ok := session["accounts"].(map[string]any); ok {
		if account, ok := accounts[AccountID].(map[string]any); ok {
			if ac, ok := account["accountCapabilities"].(map[string]any); ok {
				ac[sieveCapability] = map[string]any{"maxSizeScriptName": 512, "maxSizeScript": s.limits.MaxSizeUpload,
					"maxNumberScripts": maxSieveScripts, "maxNumberRedirects": 1, "implementation": "fake",
					"sieveExtensions":     []string{"fileinto", "special-use", "mailbox", "vacation"},
					"notificationMethods": nil, "externalLists": nil}
			}
		}
	}
	if primary, ok := session["primaryAccounts"].(map[string]string); ok {
		primary[sieveCapability] = AccountID
	}
}

func (sv *sieve) stateString() string { return strconv.FormatUint(sv.state, 10) }

func (sv *sieve) byID(id string) *sieveScript {
	for _, sc := range sv.scripts {
		if sc.id == id {
			return sc
		}
	}
	return nil
}

func (sv *sieve) named(name string, except string) bool {
	for _, sc := range sv.scripts {
		if sc.name == name && sc.id != except {
			return true
		}
	}
	return false
}

// sieveMethod runs a SieveScript method (RFC 9661 §2).
func (s *Server) sieveMethod(req *request, name string, args map[string]json.RawMessage) (map[string]any, *methodError) {
	if !s.sieve.offered || !req.using[sieveCapability] {
		return nil, errorOf("unknownMethod")
	}
	var account string
	if json.Unmarshal(args["accountId"], &account) != nil {
		return nil, errorOf("invalidArguments")
	}
	if account != AccountID {
		return nil, errorOf("accountNotFound")
	}
	switch name {
	case "SieveScript/get":
		return s.sieveGet(args)
	case "SieveScript/set":
		return s.sieveSet(req, args)
	case "SieveScript/validate":
		return s.sieveValidate(req, args)
	}
	return nil, errorOf("unknownMethod")
}

func (s *Server) sieveObject(sc *sieveScript) map[string]any {
	return map[string]any{"id": sc.id, "name": sc.name, "blobId": sc.blobID, "isActive": sc.active}
}

func (s *Server) sieveGet(args map[string]json.RawMessage) (map[string]any, *methodError) {
	var a struct {
		IDs *[]string `json:"ids"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	list, notFound := []any{}, []string{}
	if a.IDs == nil {
		for _, sc := range s.sieve.scripts {
			list = append(list, s.sieveObject(sc))
		}
	} else {
		if len(*a.IDs) > s.limits.MaxObjectsInGet {
			return nil, errorOf("requestTooLarge")
		}
		for _, id := range *a.IDs {
			if sc := s.sieve.byID(id); sc != nil {
				list = append(list, s.sieveObject(sc))
			} else {
				notFound = append(notFound, id)
			}
		}
	}
	return map[string]any{"accountId": AccountID, "state": s.sieve.stateString(), "list": list, "notFound": notFound}, nil
}

// sieveBlob is whether the blob is a script the server takes: "" when it is, else the SetError's type.
func (s *Server) sieveBlob(req *request, blobID string) (string, string) {
	b, ok := s.blobs[req.resolve(blobID)]
	switch {
	case !ok:
		return "blobNotFound", ""
	case !utf8.Valid(b.data):
		return "invalidSieve", "not UTF-8"
	case s.sieve.refuse != "":
		return "invalidSieve", s.sieve.refuse
	}
	return "", ""
}

func (s *Server) sieveSet(req *request, args map[string]json.RawMessage) (map[string]any, *methodError) {
	var a struct {
		IfInState  *string                    `json:"ifInState"`
		Create     map[string]json.RawMessage `json:"create"`
		Update     map[string]json.RawMessage `json:"update"`
		Destroy    []string                   `json:"destroy"`
		Activate   *string                    `json:"onSuccessActivateScript"`
		Deactivate bool                       `json:"onSuccessDeactivateScript"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	if len(a.Create)+len(a.Update)+len(a.Destroy) > s.limits.MaxObjectsInSet {
		return nil, errorOf("requestTooLarge")
	}
	if a.IfInState != nil && *a.IfInState != s.sieve.stateString() {
		return nil, errorOf("stateMismatch")
	}
	old := s.sieve.stateString()
	created, notCreated := map[string]any{}, map[string]any{}
	updated, notUpdated := map[string]any{}, map[string]any{}
	destroyed, notDestroyed := []string{}, map[string]any{}
	changed := false
	type props struct {
		Name   *string `json:"name"`
		BlobID *string `json:"blobId"`
	}
	for _, cid := range sortedKeys(a.Create) {
		var p props
		if json.Unmarshal(a.Create[cid], &p) != nil || p.BlobID == nil {
			notCreated[cid] = setError("invalidProperties", "")
			continue
		}
		if len(s.sieve.scripts) >= maxSieveScripts {
			notCreated[cid] = setError("overQuota", "")
			continue
		}
		name := ""
		if p.Name != nil {
			name = *p.Name
		}
		if name == "" {
			s.sieve.next++
			name = "script" + strconv.Itoa(s.sieve.next)
		}
		if s.sieve.named(name, "") {
			notCreated[cid] = setError("alreadyExists", "")
			continue
		}
		if kind, why := s.sieveBlob(req, *p.BlobID); kind != "" {
			notCreated[cid] = setError(kind, why)
			continue
		}
		s.sieve.next++
		sc := &sieveScript{id: "S" + strconv.Itoa(s.sieve.next), name: name, blobID: req.resolve(*p.BlobID)}
		s.sieve.scripts = append(s.sieve.scripts, sc)
		req.created[cid] = sc.id
		created[cid] = map[string]any{"id": sc.id, "isActive": false}
		changed = true
	}
	for _, id := range sortedKeys(a.Update) {
		sc := s.sieve.byID(id)
		var p props
		switch {
		case sc == nil:
			notUpdated[id] = setError("notFound", "")
			continue
		case json.Unmarshal(a.Update[id], &p) != nil:
			notUpdated[id] = setError("invalidProperties", "")
			continue
		}
		if p.Name != nil && (*p.Name == "" || s.sieve.named(*p.Name, id)) {
			notUpdated[id] = setError("alreadyExists", "")
			continue
		}
		if p.BlobID != nil {
			if kind, why := s.sieveBlob(req, *p.BlobID); kind != "" {
				notUpdated[id] = setError(kind, why)
				continue
			}
			sc.blobID = req.resolve(*p.BlobID)
		}
		if p.Name != nil {
			sc.name = *p.Name
		}
		updated[id] = nil
		changed = true
	}
	for _, id := range a.Destroy {
		sc := s.sieve.byID(id)
		switch {
		case sc == nil:
			notDestroyed[id] = setError("notFound", "")
		case sc.active:
			notDestroyed[id] = setError("sieveIsActive", "")
		default:
			s.sieve.scripts = slices.DeleteFunc(s.sieve.scripts, func(x *sieveScript) bool { return x == sc })
			destroyed = append(destroyed, id)
			changed = true
		}
	}
	allDone := len(notCreated)+len(notUpdated)+len(notDestroyed) == 0
	if allDone && a.Activate != nil {
		if sc := s.sieve.byID(req.resolve(*a.Activate)); sc != nil {
			for _, other := range s.sieve.scripts {
				other.active = other == sc
			}
			changed = true
		}
	} else if allDone && a.Deactivate {
		for _, sc := range s.sieve.scripts {
			sc.active = false
		}
		changed = true
	}
	if changed {
		s.sieve.state++
	}
	return map[string]any{"accountId": AccountID, "oldState": old, "newState": s.sieve.stateString(),
		"created": created, "updated": updated, "destroyed": destroyed,
		"notCreated": notCreated, "notUpdated": notUpdated, "notDestroyed": notDestroyed}, nil
}

func (s *Server) sieveValidate(req *request, args map[string]json.RawMessage) (map[string]any, *methodError) {
	var a struct {
		BlobID string `json:"blobId"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	var problem any
	if kind, why := s.sieveBlob(req, a.BlobID); kind != "" {
		problem = setError(kind, why)
	}
	return map[string]any{"accountId": AccountID, "error": problem}, nil
}

// sieveOffered is whether the session offers Sieve.
func (s *Server) sieveOffered() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sieve.offered
}
