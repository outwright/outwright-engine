// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

import (
	"testing"

	acp "github.com/coder/acp-go-sdk"
)

// decodeSeeds are FuzzDecode's seeds, run as unit cases by TestDecodeSeeds.
func decodeSeeds(_ testing.TB, add func(b []byte)) {
	add([]byte(`{"protocol":1,"type":"result","job_id":"j1","payload":{}}`))
	add([]byte(`{"protocol":1,"type":"mail"}`))
	add([]byte(`{"protocol":-3,"type":""}`))
	add([]byte(`null`))
}

func TestDecodeSeeds(t *testing.T) {
	decodeSeeds(t, func(b []byte) { checkDecode(t, b) })
}

func checkDecode(t *testing.T, b []byte) {
	_, _ = Decode(b)
	blocks := []acp.ContentBlock{acp.TextBlock(string(b))}
	_, _ = DecodeCommandRequest(blocks)
	_, _, _ = DecodeControlRequest(blocks)
}
