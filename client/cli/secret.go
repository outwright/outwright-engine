// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
)

// maxSecret is the longest secret read, in bytes.
const maxSecret = 4096

var (
	errNoInput    = errors.New("nothing was typed")
	errTooLong    = errors.New("the input is too long")
	errCannotHide = errors.New("this terminal can't hide what is typed")
)

// readLine reads one line of the input a byte at a time, so nothing after it is taken from
// whoever reads the input next; its line ending is left out.
func readLine(r io.Reader) (string, error) {
	var line []byte
	b := make([]byte, 1)
	for {
		n, err := r.Read(b)
		if n == 1 {
			if b[0] == '\n' {
				break
			}
			if len(line) == maxSecret {
				return "", errTooLong
			}
			line = append(line, b[0])
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) > 0 {
				break
			}
			if errors.Is(err, io.EOF) {
				return "", errNoInput
			}
			return "", err
		}
	}
	return strings.TrimSuffix(string(line), "\r"), nil
}

// readHidden reads a line from the terminal with its echo off, and puts the echo back after, also
// when ctx ends first (an interrupt).
func readHidden(ctx context.Context, f *os.File) (string, error) {
	restore, err := echoOff(f)
	if err != nil {
		return "", err
	}
	type read struct {
		line string
		err  error
	}
	done := make(chan read, 1)
	go func() {
		line, err := readLine(f)
		done <- read{line, err}
	}()
	select {
	case r := <-done:
		restore()
		return r.line, r.err
	case <-ctx.Done():
		restore()
		return "", ctx.Err()
	}
}
