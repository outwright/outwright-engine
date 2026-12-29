// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"encoding/json"

	adapter "github.com/outwright/outwright-engine/adapters/setup"
)

// mergeList is local's JSON object with the entries of remote's list under field appended that
// keyOf keys, keepRemote keeps and local's list lacks, up to MaxItems entries in all. Every other
// field is local's. Both are hostile: adapter.ErrMalformed when either is no object with a list
// under field, adapter.ErrTooLarge when either is over a part's limit or its list over MaxItems.
func mergeList(local, remote []byte, field string, keyOf func(json.RawMessage) (string, bool), keepRemote func(string) bool) ([]byte, error) {
	doc, held, err := readList(local, field)
	if err != nil {
		return nil, err
	}
	_, offered, err := readList(remote, field)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, raw := range held {
		if key, ok := keyOf(raw); ok {
			have[key] = true
		}
	}
	size := len(local)
	for _, raw := range offered {
		if len(held) >= MaxItems {
			break
		}
		key, ok := keyOf(raw)
		if !ok || have[key] || !keepRemote(key) || size+len(raw)+1 > adapter.MaxPartSize {
			continue
		}
		size += len(raw) + 1
		have[key] = true
		held = append(held, raw)
	}
	list, err := json.Marshal(held)
	if err != nil {
		return nil, adapter.ErrMalformed
	}
	doc[field] = list
	return EncodeJSON(doc)
}

// readList is content as a JSON object, and the list under its field.
func readList(content []byte, field string) (map[string]json.RawMessage, []json.RawMessage, error) {
	var doc map[string]json.RawMessage
	if err := DecodeJSON(content, &doc); err != nil {
		return nil, nil, err
	}
	raw, ok := doc[field]
	if doc == nil || !ok {
		return nil, nil, adapter.ErrMalformed
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil || list == nil {
		return nil, nil, adapter.ErrMalformed
	}
	if len(list) > MaxItems {
		return nil, nil, adapter.ErrTooLarge
	}
	return doc, list, nil
}
