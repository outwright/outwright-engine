// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

// The error codes of protocol.md. A command that ran and failed answers FailedCode(name).
const (
	CodeInvalidInput   = "invalid_input"
	CodeUnknownCommand = "unknown_command"
	CodeNotInPlan      = "not_in_plan"
	CodeOwnerNeeded    = "owner_needed"
	CodeResolveFailed  = "resolve_failed"
	CodeRefused        = "refused"
	CodeDeclined       = "declined"
	CodeSignInNeeded   = "sign_in_needed"
	CodeServerFailed   = "server_failed"
	CodeUnknownJob     = "unknown_job"
	CodeNotAttachable  = "not_attachable"
	CodeNotFound       = "not_found"
	CodeTooLarge       = "too_large"
	// CodeUploadNeeded is files given inline over InlineMax: they go by transfer.upload.
	CodeUploadNeeded = "upload_needed"
	// CodeJobsRunning is daemon.stop refused while jobs run or wait on the owner; its payload
	// names them ({"jobs": [snapshot]}).
	CodeJobsRunning = "jobs_running"
	// CodeStopping is a command sent after daemon.stop when_done: the daemon is stopping.
	CodeStopping = "stopping"
	// CodeOwnerChoice is, on the owner's own connection, what the gate or a command would have
	// asked the owner: msg is the question and payload its report. The app shows its own choice
	// and calls again with MetaChosen.
	CodeOwnerChoice = "owner_choice"
)

// FailedCode is the code of a command that ran and failed, cancellation included.
func FailedCode(command string) string { return command + "_failed" }

// The msg of a confirmation's CodeDeclined: the owner said no, or nobody answered in time (so the
// owner may not have seen it).
const (
	DeclinedSaidNo   = "the owner said no"
	DeclinedNoAnswer = "no answer in time"
)
