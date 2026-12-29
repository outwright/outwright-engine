// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

import "encoding/json"

// KindConfirm is the gate asking the owner: Text is what will happen, the options are ok and
// cancel, and for an agent's send or delete also ok_for_a_while and always.
const KindConfirm = "confirm"

// The answers to a confirm.
const (
	AnswerOK     = "ok"
	AnswerCancel = "cancel"
	// AnswerOKForAWhile allows this call and the agents' calls of its class in the accounts it
	// touched, for a while (GrantWhile), without asking.
	AnswerOKForAWhile = "ok_for_a_while"
	// AnswerAlways allows this call and sets the rule of its class in the accounts it touched to
	// always.
	AnswerAlways = "always"
)

// KindSetup is a question to the owner while a setup is brought here: Report is the question
// (protocol.md, "The setup questions"), Text its English words, and only the owner answers it, in
// one of Outwright's own apps or the terminal that started the command, never an agent.
const KindSetup = "setup"

// The answers to a setup question: take the other side's (for the list, bring it here), keep this
// device's, or stop with nothing brought here.
const (
	AnswerUse  = "use"
	AnswerKeep = "keep"
)

// KindPresence is a question to the owner's own app: make this device's signing key, or sign
// with it, with the owner's presence (protocol.md).
const KindPresence = "presence"

// AskOptionID is the one ACP permission option every ask carries, because ACP requires one; the
// answer travels in _meta.
const AskOptionID = "answered"

// Ask is a question the daemon puts to a client, under _meta.ow_ask of a
// session/request_permission request.
type Ask struct {
	ID      string          `json:"id"`
	Kind    string          `json:"kind,omitempty"`
	Text    string          `json:"text"`
	Options []string        `json:"options,omitempty"`
	JobID   string          `json:"job_id,omitempty"`
	Report  json.RawMessage `json:"report,omitempty"`
}

// Answer is a client's answer, under _meta.ow_answer.
type Answer struct {
	Text string `json:"text"`
	// LeaveOff is, for the list of a setup question, the addresses of the accounts the owner
	// switched off: left off this device.
	LeaveOff []string `json:"leave_off,omitempty"`
}

// The _meta keys Outwright uses.
const (
	MetaBroadcasts = "ow_broadcasts"
	// MetaWithout in the handshake is the broadcasts a client that opted in does not want, by type:
	// job and logs are honoured, every other type is sent all the same. A client that sends none
	// gets them all.
	MetaWithout  = "ow_broadcasts_without"
	MetaPlan     = "ow_plan"
	MetaSettings = "ow_settings"
	MetaAsk      = "ow_ask"
	MetaAnswer   = "ow_answer"
	// MetaChosen on a prompt is the owner's answer to an owner_choice: honoured on the owner's own
	// connection only, ignored on every other.
	MetaChosen = "ow_chosen"
	// MetaOwner in the handshake's answer is whether the connection is the owner's (the owner's own
	// in-process one, or a verified Outwright app's), which the gate never stops. It grants nothing:
	// it tells an app the daemon cannot verify why it is asked like an agent.
	MetaOwner = "ow_owner"
)

// DaemonName is the daemon's name in ACP's agentInfo.
const DaemonName = "outwrightd"
