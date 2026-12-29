// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package graph

import (
	"testing"
)

// FuzzGraphPage reads arbitrary bytes as every kind of Graph answer: none may panic, and what is
// read keeps to its caps.
func FuzzGraphPage(f *testing.F) {
	graphPageSeeds(f, func(data []byte) { f.Add(data) })
	f.Fuzz(checkGraphPage)
}

// FuzzMailMessages reads arbitrary bytes as a page of messages.
func FuzzMailMessages(f *testing.F) {
	mailMessagesSeeds(f, func(data []byte) { f.Add(data) })
	f.Fuzz(checkMailMessages)
}

// FuzzMailDelta reads arbitrary bytes as a delta page.
func FuzzMailDelta(f *testing.F) {
	mailDeltaSeeds(f, func(data []byte) { f.Add(data) })
	f.Fuzz(checkMailDelta)
}

// FuzzMailBatch reads arbitrary bytes as a $batch answer, and its bodies as messages with headers.
func FuzzMailBatch(f *testing.F) {
	mailBatchSeeds(f, func(data []byte) { f.Add(data) })
	f.Fuzz(checkMailBatch)
}

// FuzzMailFolders reads arbitrary bytes as a page of mail folders.
func FuzzMailFolders(f *testing.F) {
	mailFoldersSeeds(f, func(data []byte) { f.Add(data) })
	f.Fuzz(checkMailFolders)
}

// FuzzGraphErrorBody reads arbitrary bytes as an error answer's body.
func FuzzGraphErrorBody(f *testing.F) {
	graphErrorBodySeeds(f, func(data []byte) { f.Add(data) })
	f.Fuzz(checkGraphErrorBody)
}

// FuzzMailWriteAnswers reads arbitrary bytes as the answers to mail writes: a created or moved
// message, a created folder, an upload session.
func FuzzMailWriteAnswers(f *testing.F) {
	mailWriteAnswersSeeds(f, func(data []byte) { f.Add(data) })
	f.Fuzz(checkMailWriteAnswers)
}

// FuzzFolderMessages reads arbitrary bytes as a page of folders with their messages' ids.
func FuzzFolderMessages(f *testing.F) {
	folderMessagesSeeds(f, func(data []byte) { f.Add(data) })
	f.Fuzz(checkFolderMessages)
}

// FuzzFileListing reads arbitrary bytes as a listing of a message's attachments.
func FuzzFileListing(f *testing.F) {
	fileListingSeeds(f, func(data []byte) { f.Add(data) })
	f.Fuzz(checkFileListing)
}
