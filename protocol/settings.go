// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

import "encoding/json"

// The settings operations.
const (
	SettingsGet   = "settings.get"
	SettingsSet   = "settings.set"
	SettingsReset = "settings.reset"
)

// SettingsRequest is a settings control's operation, with the registry key for set and reset and
// the value for set.
type SettingsRequest struct {
	Operation string          `json:"operation"`
	Key       string          `json:"key,omitempty"`
	Value     json.RawMessage `json:"value,omitempty"`
}

// SettingsResponse travels in the prompt response's _meta under MetaSettings: the whole snapshot
// for get, the resulting value for set and reset.
type SettingsResponse struct {
	Snapshot json.RawMessage `json:"snapshot,omitempty"`
	Value    json.RawMessage `json:"value,omitempty"`
}
