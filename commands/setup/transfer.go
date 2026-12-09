// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"encoding/base64"
	"fmt"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/commands/transfer"
	"github.com/outwright/outwright-engine/protocol"
)

// errBoth is setup.import given the file both whole and as an upload, or neither.
var errBoth = &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "say which setup file to bring in", Param: "data"}

// importedFile is the file setup.import is given: whole in data (at most one piece), or the
// upload named.
func importedFile(ts *transfer.Transfers, params map[string]string) ([]byte, error) {
	data, token := params["data"], params["upload"]
	if (data == "") == (token == "") {
		return nil, errBoth
	}
	if token != "" {
		file, err := ts.Take(token)
		if err == nil && len(file) > protocol.SetupMaxFile {
			return nil, commands.Fail(protocol.CodeTooLarge, "the file is larger than a setup file can be")
		}
		return file, err
	}
	if base64.StdEncoding.DecodedLen(len(data)) > protocol.TransferChunk+2 {
		return nil, &commands.Failure{Code: protocol.CodeTooLarge, Msg: fmt.Sprintf("a file over %d KB is sent in pieces first", protocol.TransferChunk/1000), Use: "transfer.upload"}
	}
	file, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return nil, commands.Fail(protocol.CodeResolveFailed, "the file can't be read")
	}
	if len(file) > protocol.TransferChunk {
		return nil, &commands.Failure{Code: protocol.CodeTooLarge, Msg: fmt.Sprintf("a file over %d KB is sent in pieces first", protocol.TransferChunk/1000), Use: "transfer.upload"}
	}
	return file, nil
}
