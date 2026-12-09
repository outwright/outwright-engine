// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

import (
	"encoding/json"
	"errors"
	"fmt"

	acp "github.com/coder/acp-go-sdk"
)

// CommandRequest is the single text block of the ACP prompt that submits a command.
type CommandRequest struct {
	Command     string            `json:"command"`
	Params      map[string]string `json:"params,omitempty"`
	Cursor      string            `json:"cursor,omitempty"`
	ExpectOwner bool              `json:"expect_owner,omitempty"`
}

// ControlRequest is the reserved envelope of a settings control: not a command, never a job.
type ControlRequest struct {
	Control  string           `json:"control"`
	Settings *SettingsRequest `json:"settings,omitempty"`
}

// ControlSettings is the one control there is.
const ControlSettings = "settings"

var errOneTextBlock = errors.New("protocol: a prompt is exactly one text block")

func oneText(blocks []acp.ContentBlock) ([]byte, error) {
	if len(blocks) != 1 || blocks[0].Text == nil {
		return nil, errOneTextBlock
	}
	return []byte(blocks[0].Text.Text), nil
}

// DecodeCommandRequest reads a prompt's blocks as a CommandRequest.
func DecodeCommandRequest(blocks []acp.ContentBlock) (CommandRequest, error) {
	b, err := oneText(blocks)
	if err != nil {
		return CommandRequest{}, err
	}
	var r CommandRequest
	if err := json.Unmarshal(b, &r); err != nil {
		return CommandRequest{}, fmt.Errorf("protocol: decode command request: %w", err)
	}
	if r.Command == "" {
		return CommandRequest{}, errors.New("protocol: command request names no command")
	}
	return r, nil
}

// DecodeControlRequest recognises a control envelope. isControl is false for a prompt without
// "control", which is then a command; an unknown control is refused.
func DecodeControlRequest(blocks []acp.ContentBlock) (req ControlRequest, isControl bool, err error) {
	b, err := oneText(blocks)
	if err != nil {
		return ControlRequest{}, false, err
	}
	if err := json.Unmarshal(b, &req); err != nil {
		return ControlRequest{}, false, fmt.Errorf("protocol: decode control request: %w", err)
	}
	if req.Control == "" {
		return ControlRequest{}, false, nil
	}
	if req.Control != ControlSettings || req.Settings == nil {
		return ControlRequest{}, true, fmt.Errorf("protocol: unknown control %q", req.Control)
	}
	switch req.Settings.Operation {
	case SettingsGet, SettingsSet, SettingsReset:
	default:
		return ControlRequest{}, true, fmt.Errorf("protocol: unknown settings operation %q", req.Settings.Operation)
	}
	return req, true, nil
}
