// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package vcard

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"slices"
	"strings"
	"testing"
)

func vcf(version string, lines ...string) []byte {
	all := append(append([]string{"BEGIN:VCARD", "VERSION:" + version}, lines...), "END:VCARD", "")
	return []byte(strings.Join(all, "\r\n"))
}

func firstCard(t *testing.T, data []byte) Card {
	t.Helper()
	cards, err := Read(data)
	if err != nil || len(cards) != 1 {
		t.Fatalf("%d cards, %v", len(cards), err)
	}
	return cards[0]
}

func equalProps(a, b []Property) bool { return slices.EqualFunc(a, b, Property.Equal) }

// pngHeader is the start of a PNG claiming width × height pixels: the signature and the IHDR
// chunk, all a header reader looks at.
func pngHeader(width, height uint32) []byte {
	ihdr := binary.BigEndian.AppendUint32([]byte("IHDR"), width)
	ihdr = binary.BigEndian.AppendUint32(ihdr, height)
	ihdr = append(ihdr, 8, 0, 0, 0, 0)
	out := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}
	out = binary.BigEndian.AppendUint32(out, 13)
	out = append(out, ihdr...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(ihdr))
}

func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }

// box is an ISOBMFF box of kind holding body.
func box(kind string, body ...[]byte) []byte {
	inner := bytes.Join(body, nil)
	return append(append(be32(uint32(8+len(inner))), kind...), inner...)
}

// fullBox is a box with a version and flags before its body.
func fullBox(kind string, body ...[]byte) []byte {
	return box(kind, append([][]byte{{0, 0, 0, 0}}, body...)...)
}

func ispe(width, height uint32) []byte { return fullBox("ispe", be32(width), be32(height)) }

// heic is the start of a HEIC file whose image properties are props: ftyp, then meta with a
// handler and iprp/ipco.
func heic(brand string, props ...[]byte) []byte {
	ftyp := box("ftyp", []byte(brand), be32(0), []byte(brand))
	hdlr := fullBox("hdlr", be32(0), []byte("pict"), make([]byte, 13))
	meta := fullBox("meta", hdlr, box("iprp", box("ipco", props...)))
	return append(ftyp, meta...)
}

// byteOrder is either of binary.LittleEndian and binary.BigEndian.
type byteOrder interface {
	binary.ByteOrder
	binary.AppendByteOrder
}

// tiff is a TIFF header with an IFD per size, each holding width and height as SHORT or LONG,
// chained in order.
func tiff(order byteOrder, short bool, sizes ...[2]uint32) []byte {
	out := []byte("II*\x00")
	if order == binary.BigEndian {
		out = []byte("MM\x00*")
	}
	out = order.AppendUint32(out, 8)
	for i, size := range sizes {
		out = order.AppendUint16(out, 2)
		for j, tag := range []uint16{256, 257} {
			out = order.AppendUint16(out, tag)
			value := make([]byte, 4)
			if short {
				out = order.AppendUint16(out, 3)
				order.PutUint16(value, uint16(size[j]))
			} else {
				out = order.AppendUint16(out, 4)
				order.PutUint32(value, size[j])
			}
			out = order.AppendUint32(out, 1)
			out = append(out, value...)
		}
		next := uint32(0)
		if i+1 < len(sizes) {
			next = uint32(len(out) + 4)
		}
		out = order.AppendUint32(out, next)
	}
	return out
}

// checkPhoto holds that SafePhoto never panics and takes nothing past the cap it can see.
func checkPhoto(t *testing.T, data []byte) {
	if !SafePhoto(data) {
		return
	}
	w, h, ok := photoSize(data)
	if !ok || w < 1 || h < 1 || w > MaxPhotoSide || h > MaxPhotoSide {
		t.Errorf("%x taken as %d × %d", data, w, h)
	}
}

// photoSeeds are FuzzSafePhoto's seeds, run as unit cases by TestPhotoSeeds: a PNG, a HEIC with a
// thumbnail beside its image, and TIFFs of either byte order, with and without a thumbnail.
func photoSeeds() [][]byte {
	return [][]byte{
		pngHeader(10, 10),
		heic("heic", ispe(512, 512), ispe(4032, 3024)),
		tiff(binary.LittleEndian, true, [2]uint32{3000, 2000}, [2]uint32{160, 120}),
		tiff(binary.BigEndian, false, [2]uint32{3000, 2000}),
	}
}
