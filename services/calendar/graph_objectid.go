// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"bytes"
	"encoding/hex"
	"strings"
	"unicode/utf8"
)

// Graph's iCalUId is a meeting's GlobalObjectId in hex ([MS-OXOCAL] 2.2.1.27): a class id, the
// occurrence's date (zero for the whole meeting), creation time, eight reserved bytes, then the
// data's length and the data. The iCalendar UID it stands for ([MS-OXCICAL] 2.1.3.1.1.20.26) is
// the one embedded after "vCal-Uid" when a meeting came from outside Exchange, else the hex of
// the id with its date cleared (GraphGlobalObjectID.swift).

var (
	goidClass  = []byte{0x04, 0x00, 0x00, 0x00, 0x82, 0x00, 0xE0, 0x00, 0x74, 0xC5, 0xB7, 0x10, 0x1A, 0x82, 0xE0, 0x08}
	goidMarker = append([]byte("vCal-Uid"), 0x01, 0x00, 0x00, 0x00)
)

const (
	// goidHeader is the data's offset: class id 16, date 4, creation time 8, reserved 8, length 4.
	goidHeader = 40
	goidMaxHex = 4_096
)

// graphUID is the UID iCalUId stands for; iCalUId itself when it is no GlobalObjectId.
func graphUID(iCalUId string) string {
	if len(iCalUId)%2 != 0 || len(iCalUId) > goidMaxHex {
		return iCalUId
	}
	b, err := hex.DecodeString(iCalUId)
	if err != nil || len(b) < goidHeader || !bytes.Equal(b[:16], goidClass) {
		return iCalUId
	}
	size := int(b[36]) | int(b[37])<<8 | int(b[38])<<16 | int(b[39])<<24
	if size > len(b)-goidHeader {
		return iCalUId
	}
	data := b[goidHeader : goidHeader+size]
	if len(data) > len(goidMarker) && bytes.HasPrefix(data, goidMarker) {
		text := data[len(goidMarker):]
		if end := bytes.IndexByte(text, 0); end >= 0 {
			text = text[:end]
		}
		if len(text) > 0 && utf8.Valid(text) {
			return string(text)
		}
	}
	clean := bytes.Clone(b)
	clear(clean[16:20])
	return strings.ToUpper(hex.EncodeToString(clean))
}
