// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

// SetupMaxFile is the largest setup file, the format's (SETUP_FILE.md). It moves in pieces, as
// every file does (TransferChunk).
const SetupMaxFile = 16 << 20
