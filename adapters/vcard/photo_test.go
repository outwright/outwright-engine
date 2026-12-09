// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package vcard

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// The app reads HEIC and TIFF photos (Apple's ImageIO), so the guard reads their sizes from the
// header as it does a PNG's: an ISOBMFF `ispe` property, TIFF's ImageWidth and ImageLength.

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

func TestAHEICPhotoIsKept(t *testing.T) {
	for _, brand := range []string{"heic", "heix", "mif1"} {
		if !SafePhoto(heic(brand, ispe(4032, 3024))) {
			t.Errorf("%s: an ordinary photo was refused", brand)
		}
	}
	// An iPhone photo is a grid of small tiles and the grid's own size.
	if !SafePhoto(heic("heic", ispe(512, 512), ispe(4032, 3024), ispe(320, 240))) {
		t.Error("a grid photo was refused")
	}
}

func TestAHEICBombIsRefused(t *testing.T) {
	bomb := heic("heic", ispe(50_000, 50_000))
	if len(bomb) > 128 {
		t.Fatalf("%d bytes", len(bomb))
	}
	cases := map[string][]byte{
		"bomb":           bomb,
		"wide":           heic("heic", ispe(MaxPhotoSide+1, 1)),
		"tall":           heic("heic", ispe(1, MaxPhotoSide+1)),
		"a tile is fine": heic("heic", ispe(512, 512), ispe(50_000, 40_000)),
		"empty":          heic("heic", ispe(0, 10)),
		"no size":        heic("heic"),
		"not HEIF":       heic("isom", ispe(10, 10)),
	}
	for name, data := range cases {
		if SafePhoto(data) {
			t.Errorf("%s was taken", name)
		}
	}
}

func TestATIFFPhotoIsKept(t *testing.T) {
	for _, order := range []byteOrder{binary.LittleEndian, binary.BigEndian} {
		for _, short := range []bool{true, false} {
			if !SafePhoto(tiff(order, short, [2]uint32{3000, 2000})) {
				t.Errorf("%v short %v: an ordinary photo was refused", order, short)
			}
		}
	}
	if !SafePhoto(tiff(binary.LittleEndian, false, [2]uint32{3000, 2000}, [2]uint32{160, 120})) {
		t.Error("a photo with a thumbnail was refused")
	}
}

func TestATIFFBombIsRefused(t *testing.T) {
	for _, order := range []byteOrder{binary.LittleEndian, binary.BigEndian} {
		cases := map[string][]byte{
			"bomb":               tiff(order, false, [2]uint32{50_000, 50_000}),
			"short past the cap": tiff(order, true, [2]uint32{60_000, 10}),
			"tall":               tiff(order, false, [2]uint32{1, MaxPhotoSide + 1}),
			"a later page":       tiff(order, false, [2]uint32{100, 100}, [2]uint32{50_000, 50_000}),
			"empty":              tiff(order, false, [2]uint32{0, 10}),
		}
		for name, data := range cases {
			if SafePhoto(data) {
				t.Errorf("%v %s was taken", order, name)
			}
		}
	}
}

func TestATIFFWithoutASideIsRefused(t *testing.T) {
	data := tiff(binary.LittleEndian, false, [2]uint32{100, 100})
	binary.LittleEndian.PutUint16(data[10+12:], 999) // the second entry is no longer ImageLength
	if SafePhoto(data) {
		t.Error("a TIFF without a height was taken")
	}
}

func TestATIFFWhoseIFDsLoopEnds(t *testing.T) {
	data := tiff(binary.LittleEndian, false, [2]uint32{100, 100})
	binary.LittleEndian.PutUint32(data[len(data)-4:], 8) // the next IFD is itself
	SafePhoto(data)                                      // ends, either way
	big := tiff(binary.BigEndian, false, [2]uint32{100, 100})
	binary.BigEndian.PutUint32(big[len(big)-4:], 8)
	SafePhoto(big)
}

func TestTruncatedHEICAndTIFFAreRefused(t *testing.T) {
	for _, whole := range [][]byte{
		heic("heic", ispe(4032, 3024)),
		tiff(binary.LittleEndian, false, [2]uint32{3000, 2000}),
		tiff(binary.BigEndian, true, [2]uint32{3000, 2000}),
	} {
		for cut := range len(whole) {
			if SafePhoto(whole[:cut]) {
				t.Errorf("%d of %d bytes were taken", cut, len(whole))
			}
		}
	}
}

func TestHostileBoxSizesAreRefused(t *testing.T) {
	good := heic("heic", ispe(100, 100))
	meta := bytes.Index(good, []byte("meta")) - 4
	for name, size := range map[string]uint32{"past the end": 0xFFFF_FFFF, "smaller than a header": 3, "64-bit": 1} {
		data := bytes.Clone(good)
		binary.BigEndian.PutUint32(data[meta:], size)
		if SafePhoto(data) {
			t.Errorf("%s was taken", name)
		}
	}
	// A box extending to the end (size 0) is allowed for the last one.
	last := bytes.Clone(good)
	binary.BigEndian.PutUint32(last[meta:], 0)
	if !SafePhoto(last) {
		t.Error("a last box of size 0 was refused")
	}
	// Ten thousand empty boxes before meta: the walk is bounded and the photo refused.
	ftyp := good[:meta]
	many := append(bytes.Clone(ftyp), bytes.Repeat(box("free"), 10_000)...)
	if SafePhoto(append(many, good[meta:]...)) {
		t.Error("a photo behind ten thousand boxes was taken")
	}
}

// TestTheLargestImageOfAPhotoCountsWhereverItIs: a HEIF's or TIFF's largest image counts whether
// it comes before or after a small one.
func TestTheLargestImageOfAPhotoCountsWhereverItIs(t *testing.T) {
	cases := map[string][]byte{
		"HEIF tile last":  heic("heic", ispe(512, 512), ispe(50_000, 50_000)),
		"HEIF tile first": heic("heic", ispe(50_000, 50_000), ispe(512, 512)),
		"HEIF wide first": heic("heic", ispe(50_000, 10), ispe(10, 10)),
		"HEIF tall first": heic("heic", ispe(10, 50_000), ispe(10, 10)),
	}
	for _, order := range []byteOrder{binary.LittleEndian, binary.BigEndian} {
		cases["TIFF page last "+order.String()] = tiff(order, false, [2]uint32{100, 100}, [2]uint32{50_000, 50_000})
		cases["TIFF page first "+order.String()] = tiff(order, false, [2]uint32{50_000, 50_000}, [2]uint32{100, 100})
		cases["TIFF wide first "+order.String()] = tiff(order, false, [2]uint32{50_000, 10}, [2]uint32{10, 10})
		cases["TIFF tall first "+order.String()] = tiff(order, false, [2]uint32{10, 50_000}, [2]uint32{10, 10})
	}
	for name, data := range cases {
		if SafePhoto(data) {
			t.Errorf("%s was taken", name)
		}
	}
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

func TestPhotoSeeds(t *testing.T) {
	for _, b := range photoSeeds() {
		checkPhoto(t, b)
	}
}
