// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"rsc.io/qr"
)

// quietZone is the light border a QR code needs around it, in modules.
const quietZone = 4

// Black on white, whatever the terminal's own colours, so the code scans in a dark terminal and a
// light one alike: the 256-colour palette's fixed black and white (a theme may change the basic
// eight); then the colours back.
const (
	blackOnWhite = "\x1b[38;5;16;48;5;231m"
	plain        = "\x1b[0m"
)

// drawQR draws text as a QR code (error correction M) in half blocks, two modules a character row,
// with its quiet zone, then a blank line and the text itself, which is printed even when it can't
// be drawn.
func drawQR(w io.Writer, text string) error {
	code, err := qr.Encode(text, qr.M)
	if err != nil {
		_, _ = fmt.Fprintf(w, "\n%s\n", text)
		return err
	}
	dark := func(x, y int) bool {
		x, y = x-quietZone, y-quietZone
		return x >= 0 && y >= 0 && x < code.Size && y < code.Size && code.Black(x, y)
	}
	side := code.Size + 2*quietZone
	var b strings.Builder
	for y := 0; y < side; y += 2 {
		b.WriteString(blackOnWhite)
		for x := range side {
			top, bottom := dark(x, y), y+1 < side && dark(x, y+1)
			switch {
			case top && bottom:
				b.WriteRune('█')
			case top:
				b.WriteRune('▀')
			case bottom:
				b.WriteRune('▄')
			default:
				b.WriteRune(' ')
			}
		}
		b.WriteString(plain + "\n")
	}
	_, err = fmt.Fprintf(w, "%s\n%s\n", b.String(), text)
	return err
}

// pairingCode is the pairing code a progress event carries for the owner to scan, if any.
func pairingCode(payload json.RawMessage) (string, bool) {
	var p struct {
		Code string `json:"pairing_code"`
	}
	if len(payload) == 0 || json.Unmarshal(payload, &p) != nil || p.Code == "" {
		return "", false
	}
	return p.Code, true
}
