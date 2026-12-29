// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"encoding/json"
	"errors"
	"unicode/utf8"
)

// Sieve scripts over JMAP (RFC 9661): the account's scripts, a script's content, a script made,
// changed, activated or destroyed under the state it was read in, and a script checked before it
// is kept. A script's content goes as a blob through the upload endpoint (RFC 8620 §6.1). Every
// answer is read as hostile, as mail's are.

// ErrStateMismatch is a /set whose ifInState is no longer the server's (RFC 8620 §5.3): nothing
// was changed, and what is held is read again.
var ErrStateMismatch = errors.New("jmap: the state changed on the server")

const (
	// maxSieveScripts is the most scripts read from one SieveScript/get.
	maxSieveScripts = 1000
	// maxSieveContent is the largest script read or written.
	maxSieveContent = 1 << 20
	// maxSieveExtensions is the most Sieve extensions read from a session, maxSieveExtension the
	// longest name kept.
	maxSieveExtensions = 256
	maxSieveExtension  = 128
	// sieveType is a Sieve script's media type (RFC 5228 §6).
	sieveType = "application/sieve"
)

// HasSieve is whether the session offers Sieve scripts (RFC 9661) in an account of its own.
func (s Session) HasSieve() bool { return s.SieveAccount != "" }

// SieveScript is a script as the server lists it (RFC 9661 §2).
type SieveScript struct {
	ID, Name, BlobID string
	IsActive         bool
}

// SieveWrite is one change to a script: with Destroy, ID is destroyed, the active script made
// inactive first when Deactivate (the server keeps an active script); else Content is kept as the
// script ID (a new one named Name when ID is ""; Name, when set, renames an existing one), made
// the active script when Activate.
type SieveWrite struct {
	ID, Name, Content             string
	Activate, Destroy, Deactivate bool
}

// SieveScripts is every script of the account and the SieveScript state; a session without Sieve
// is ErrNotFound.
func (c *Client) SieveScripts(ctx context.Context) ([]SieveScript, string, error) {
	if !c.session.HasSieve() {
		return nil, "", ErrNotFound
	}
	responses, err := c.callUsing(ctx, sieveCapability, []invocation{{name: "SieveScript/get", id: "0",
		args: c.sieveArgs(map[string]any{"ids": nil, "properties": []string{"id", "name", "blobId", "isActive"}})}})
	if err != nil {
		return nil, "", err
	}
	raw, err := result(responses, "0", "SieveScript/get")
	if err != nil {
		return nil, "", err
	}
	return readSieveScripts(raw)
}

// SieveContent is the script blob's text; one larger than maxSieveContent is ErrTooLarge, one not
// UTF-8 (RFC 5228 §2.1) ErrMalformed.
func (c *Client) SieveContent(ctx context.Context, blobID string) (string, error) {
	if !c.session.HasSieve() {
		return "", ErrNotFound
	}
	data, err := c.download(ctx, c.session.SieveAccount, blobID, "script.sieve", sieveType, maxSieveContent)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(data) {
		return "", ErrMalformed
	}
	return string(data), nil
}

// PutSieve makes the change w in one SieveScript/set, under ifInState when it is set: a state no
// longer the server's is ErrStateMismatch, a change the server refused a *MethodError with the
// SetError's type (invalidSieve, sieveIsActive, alreadyExists…).
func (c *Client) PutSieve(ctx context.Context, ifInState string, w SieveWrite) error {
	if !c.session.HasSieve() {
		return ErrNotFound
	}
	fields := map[string]any{}
	if ifInState != "" {
		fields["ifInState"] = ifInState
	}
	key := w.ID
	switch {
	case w.Destroy:
		if !validID(w.ID) {
			return ErrNotFound
		}
		fields["destroy"] = []string{w.ID}
	default:
		if w.ID != "" && !validID(w.ID) {
			return ErrNotFound
		}
		blobID, err := c.uploadSieve(ctx, w.Content)
		if err != nil {
			return err
		}
		script := map[string]any{"blobId": blobID}
		if w.Name != "" {
			script["name"] = w.Name
		}
		activate := w.ID
		if w.ID == "" {
			key, activate = "s", "#s"
			fields["create"] = map[string]any{key: script}
		} else {
			fields["update"] = map[string]any{w.ID: script}
		}
		if w.Activate {
			fields["onSuccessActivateScript"] = activate
		}
	}
	calls := []invocation{{name: "SieveScript/set", id: "0", args: c.sieveArgs(fields)}}
	if w.Destroy && w.Deactivate {
		// The active script made inactive first, under the state; the destroy after it in the
		// same request (RFC 9661 §2.2 deactivates after its own destroys).
		first := map[string]any{"onSuccessDeactivateScript": true}
		if ifInState != "" {
			first["ifInState"] = ifInState
		}
		delete(fields, "ifInState")
		calls = []invocation{{name: "SieveScript/set", id: "d", args: c.sieveArgs(first)},
			{name: "SieveScript/set", id: "0", args: c.sieveArgs(fields)}}
	}
	responses, err := c.callUsing(ctx, sieveCapability, calls)
	if err != nil {
		return err
	}
	if len(calls) > 1 {
		if _, err := result(responses, "d", "SieveScript/set"); err != nil {
			var m *MethodError
			if errors.As(err, &m) && m.Type == "stateMismatch" {
				return ErrStateMismatch
			}
			return err
		}
	}
	raw, err := result(responses, "0", "SieveScript/set")
	var m *MethodError
	if errors.As(err, &m) && m.Type == "stateMismatch" {
		return ErrStateMismatch
	}
	if err != nil {
		return err
	}
	return readSieveSet(raw, key)
}

// ValidateSieve asks the server whether it would take content as a script (SieveScript/validate):
// nil when it would, a *MethodError with the SetError's type (invalidSieve) when not.
func (c *Client) ValidateSieve(ctx context.Context, content string) error {
	if !c.session.HasSieve() {
		return ErrNotFound
	}
	blobID, err := c.uploadSieve(ctx, content)
	if err != nil {
		return err
	}
	responses, err := c.callUsing(ctx, sieveCapability, []invocation{{name: "SieveScript/validate", id: "0",
		args: c.sieveArgs(map[string]any{"blobId": blobID})}})
	if err != nil {
		return err
	}
	raw, err := result(responses, "0", "SieveScript/validate")
	if err != nil {
		return err
	}
	return readSieveValidate(raw)
}

// uploadSieve keeps content as a script blob in the Sieve account; its id.
func (c *Client) uploadSieve(ctx context.Context, content string) (string, error) {
	if len(content) > maxSieveContent {
		return "", ErrTooLarge
	}
	if !utf8.ValidString(content) {
		return "", ErrMalformed
	}
	return c.upload(ctx, c.session.SieveAccount, []byte(content), sieveType)
}

// sieveArgs are a method's arguments with the Sieve account's id.
func (c *Client) sieveArgs(fields map[string]any) json.RawMessage {
	fields["accountId"] = c.session.SieveAccount
	b, err := json.Marshal(fields)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

// readSieveScripts is SieveScript/get's list, each with an id and a blob, at most maxSieveScripts,
// and its state. More than one active script (RFC 9661 allows one) is ErrMalformed: which one runs
// cannot be told.
func readSieveScripts(raw []byte) ([]SieveScript, string, error) {
	var r struct {
		State string            `json:"state"`
		List  []json.RawMessage `json:"list"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return nil, "", ErrMalformed
	}
	out, active := []SieveScript{}, 0
	for _, item := range r.List {
		if len(out) == maxSieveScripts {
			break
		}
		var s struct {
			ID       string  `json:"id"`
			Name     *string `json:"name"`
			BlobID   string  `json:"blobId"`
			IsActive bool    `json:"isActive"`
		}
		if json.Unmarshal(item, &s) != nil || !validID(s.ID) || !validID(s.BlobID) {
			continue
		}
		script := SieveScript{ID: s.ID, BlobID: s.BlobID, IsActive: s.IsActive}
		if s.Name != nil {
			script.Name = clip(*s.Name, maxString)
		}
		if s.IsActive {
			active++
		}
		out = append(out, script)
	}
	if active > 1 {
		return nil, "", ErrMalformed
	}
	return out, clip(r.State, maxString), nil
}

// readSieveSet is whether SieveScript/set did the change keyed so (a creation id or a script's
// id): nil when it was created, updated or destroyed, the SetError's type when refused.
func readSieveSet(raw []byte, key string) error {
	r, err := readSetResult(raw)
	if err != nil {
		return err
	}
	if _, ok := r.Created[key]; ok || contains(r.Updated, key) || contains(r.Destroyed, key) {
		return nil
	}
	for _, not := range []map[string]string{r.NotCreated, r.NotUpdated, r.NotDestroyed} {
		if kind, ok := not[key]; ok {
			return &MethodError{Type: kind}
		}
	}
	return ErrMalformed
}

// readSieveValidate is SieveScript/validate's answer: nil for no error, else its type.
func readSieveValidate(raw []byte) error {
	var r struct {
		Error *struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return ErrMalformed
	}
	if r.Error == nil {
		return nil
	}
	return &MethodError{Type: clip(r.Error.Type, 64)}
}
