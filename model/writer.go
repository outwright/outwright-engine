// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

// Writer is who writes a message, for its default signature and nothing else: an agent (through
// the MCP server) or a person, on the platform the engine runs on ("macOS", "iOS"). No class, rule
// or confirmation depends on it, so a client claiming to be an agent, or not, gains nothing.
type Writer struct {
	Agent    bool
	Platform string
}
