// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"bytes"
	"image"
	"image/color"
	"regexp"
	"strings"
	"testing"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"

	"github.com/outwright/outwright-engine/protocol"
)

const samplePairingCode = "OWSETUP:1:Q2xhc3NpY2FsIHRlc3QgY29kZQ:192.0.2.10:7443"

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m")

// modules reads the drawn QR code's lines back into dark (true) and light modules.
func modules(t *testing.T, drawn string) [][]bool {
	t.Helper()
	var grid [][]bool
	for _, line := range strings.Split(ansi.ReplaceAllString(drawn, ""), "\n") {
		if !strings.ContainsAny(line, "█▀▄") && strings.TrimSpace(line) != "" || line == "" {
			if len(grid) > 0 {
				break
			}
			continue
		}
		top, bottom := []bool{}, []bool{}
		for _, r := range line {
			top = append(top, r == '█' || r == '▀')
			bottom = append(bottom, r == '█' || r == '▄')
		}
		grid = append(grid, top, bottom)
	}
	return grid
}

// decode reads modules as a picture, four pixels a module, and decodes it.
func decode(t *testing.T, grid [][]bool) string {
	t.Helper()
	const scale = 4
	img := image.NewGray(image.Rect(0, 0, len(grid[0])*scale, len(grid)*scale))
	for y := range img.Bounds().Dy() {
		for x := range img.Bounds().Dx() {
			c := color.Gray{Y: 255}
			if row := grid[y/scale]; x/scale < len(row) && row[x/scale] {
				c = color.Gray{Y: 0}
			}
			img.SetGray(x, y, c)
		}
	}
	bmp, err := gozxing.NewBinaryBitmapFromImage(img)
	if err != nil {
		t.Fatal(err)
	}
	res, err := qrcode.NewQRCodeReader().Decode(bmp, nil)
	if err != nil {
		t.Fatalf("the drawn code does not decode: %v", err)
	}
	return res.GetText()
}

func TestTheQRCodeEncodesTheText(t *testing.T) {
	var b bytes.Buffer
	if err := drawQR(&b, samplePairingCode); err != nil {
		t.Fatal(err)
	}
	if got := decode(t, modules(t, b.String())); got != samplePairingCode {
		t.Fatalf("decoded %q", got)
	}
}

func TestTheCodeTextIsAlwaysPrinted(t *testing.T) {
	var b bytes.Buffer
	_ = drawQR(&b, samplePairingCode)
	if !strings.Contains(b.String(), "\n"+samplePairingCode+"\n") {
		t.Fatalf("drawn %q", b.String())
	}
	// A text no QR code holds is still printed.
	b.Reset()
	long := strings.Repeat("x", 8000)
	_ = drawQR(&b, long)
	if !strings.Contains(b.String(), long) {
		t.Fatal("the text is not printed when it can't be drawn")
	}
}

// Not on a terminal (a pipe, a log, an agent's shell) the code is its text alone, with no colours
// or blocks to garble what reads it.
func TestOffATerminalThePairingCodeIsItsText(t *testing.T) {
	var out, errOut bytes.Buffer
	r := renderer{out: &out, err: &errOut}
	r.progress(protocol.Event{Type: protocol.TypeProgress, Note: "Scan or type this code on your other device: " + samplePairingCode,
		Payload: []byte(`{"pairing_code":"` + samplePairingCode + `"}`)})
	if got := errOut.String(); strings.ContainsAny(got, "\x1b█▀▄") || !strings.Contains(got, samplePairingCode) {
		t.Fatalf("drawn %q", got)
	}
}

func TestThePairingProgressDrawsTheCode(t *testing.T) {
	var out, errOut bytes.Buffer
	r := renderer{out: &out, err: &errOut, terminal: true}
	r.progress(protocol.Event{Type: protocol.TypeProgress, Note: "Scan or type this code on your other device: " + samplePairingCode,
		Payload: []byte(`{"pairing_code":"` + samplePairingCode + `"}`)})
	if got := decode(t, modules(t, errOut.String())); got != samplePairingCode {
		t.Fatalf("decoded %q", got)
	}
	errOut.Reset()
	r.progress(protocol.Event{Type: protocol.TypeProgress, Note: "Looking for the other device"})
	if strings.ContainsAny(errOut.String(), "█▀▄") || errOut.Len() == 0 {
		t.Fatalf("a plain note: %q", errOut.String())
	}
}
