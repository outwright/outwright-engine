// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

// A file larger than a message comfortably carries (a setup file, an attachment) moves between a
// client and the daemon in pieces, so no message comes near the line a connection takes: a
// command answers it as a download read through transfer.download, and takes it as an upload
// sent through transfer.upload (protocol.md, Transfers).
const (
	// TransferChunk is the most octets one piece carries: in base64, with its answer, well under
	// 1 MiB.
	TransferChunk = 512 << 10
	// TransferMaxFile is the largest file a transfer holds: a message's attachments together, the
	// most any command takes.
	TransferMaxFile = 25 << 20
	// InlineMax is the most octets of files a command takes inline in its params; more go by
	// transfer.upload.
	InlineMax = 1 << 20
	// MaxLine is the longest line the daemon writes, well under what the ACP SDK's clients read
	// (10 MiB): an answer that would not fit fails its command as too_large, never the connection.
	MaxLine = 8 << 20
)
