// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"errors"
	"io"
	"os"
)

// maxText is the most text a message takes from the input.
const maxText = 16 << 20

// textFromInput sets a message's text from the input, as a command line takes it: when --text is -,
// or not given and the input is a pipe or a file. Given text stays.
func textFromInput(params map[string]string, stdin io.Reader) error {
	text, given := params["text"]
	if given && text != "-" {
		return nil
	}
	// Only a pipe or a file ends: a terminal is a person typing, and a socket or a device left
	// open would keep the command waiting.
	if f, ok := stdin.(*os.File); !given && ok {
		info, err := f.Stat()
		if err != nil || isTerminal(f) || info.Mode()&os.ModeNamedPipe == 0 && !info.Mode().IsRegular() {
			return nil
		}
	}
	data, err := io.ReadAll(io.LimitReader(stdin, maxText+1))
	switch {
	case err != nil:
		return errors.New("the text could not be read from the input")
	case len(data) > maxText:
		return errors.New("the text from the input is longer than a message takes (16 MiB)")
	}
	if given || len(data) > 0 {
		params["text"] = string(data)
	}
	return nil
}
