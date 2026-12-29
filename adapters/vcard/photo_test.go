// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package vcard

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// The photo guard reads a photo's claimed size from its header (PNG, HEIC, TIFF) and refuses one
// past the side cap, set here to 100 so every case is a few bytes.
func TestVCardPhotos(t *testing.T) {
	limits := DefaultLimits()
	limits.MaxPhotoSide = 100
	safe := func(data []byte) bool { return SafePhotoWithin(data, limits) }
	step := func(name string, body func(t *testing.T)) {
		if !t.Run(name, body) {
			t.FailNow()
		}
	}
	orders := []byteOrder{binary.LittleEndian, binary.BigEndian}

	step("a PNG within the cap is kept; a bomb or a side past it is refused; unreadable bytes are no photo", func(t *testing.T) {
		if !safe(pngHeader(100, 2)) {
			t.Error("an ordinary photo was refused")
		}
		if safe(pngHeader(50_000, 50_000)) || safe(pngHeader(101, 1)) || safe(pngHeader(1, 101)) {
			t.Error("a PNG past the cap was taken")
		}
		if safe(bytes.Repeat([]byte{7}, 64)) || safe(nil) || safe(pngHeader(0, 5)) {
			t.Error("unreadable bytes were taken")
		}
		if !SafePhoto(pngHeader(MaxPhotoSide, 2)) || SafePhoto(pngHeader(MaxPhotoSide+1, 1)) {
			t.Error("the default cap is not the real one")
		}
	})

	step("a HEIC is kept, and a bomb, a wrong brand or a missing size refused", func(t *testing.T) {
		if !safe(heic("heic", ispe(100, 100))) || !safe(heic("heic", ispe(50, 50), ispe(100, 80))) {
			t.Error("an ordinary HEIC was refused")
		}
		for name, data := range map[string][]byte{
			"bomb":     heic("heic", ispe(50_000, 50_000)),
			"wide":     heic("heic", ispe(101, 1)),
			"tall":     heic("heic", ispe(1, 101)),
			"empty":    heic("heic", ispe(0, 10)),
			"no size":  heic("heic"),
			"not HEIF": heic("isom", ispe(10, 10)),
		} {
			if safe(data) {
				t.Errorf("%s was taken", name)
			}
		}
	})

	step("a TIFF of either byte order and width type is kept, and a bomb or an empty side refused", func(t *testing.T) {
		for _, order := range orders {
			for _, short := range []bool{true, false} {
				if !safe(tiff(order, short, [2]uint32{90, 60})) {
					t.Errorf("%v short %v: an ordinary photo was refused", order, short)
				}
			}
			if !safe(tiff(order, false, [2]uint32{90, 60}, [2]uint32{16, 12})) {
				t.Errorf("%v: a photo with a thumbnail was refused", order)
			}
			for name, data := range map[string][]byte{
				"bomb":               tiff(order, false, [2]uint32{50_000, 50_000}),
				"short past the cap": tiff(order, true, [2]uint32{60_000, 10}),
				"tall":               tiff(order, false, [2]uint32{1, 101}),
				"empty":              tiff(order, false, [2]uint32{0, 10}),
			} {
				if safe(data) {
					t.Errorf("%v %s was taken", order, name)
				}
			}
		}
	})

	step("the largest image of a photo counts wherever it is", func(t *testing.T) {
		cases := map[string][]byte{
			"HEIF tile last":  heic("heic", ispe(50, 50), ispe(5_000, 5_000)),
			"HEIF tile first": heic("heic", ispe(5_000, 5_000), ispe(50, 50)),
			"HEIF wide first": heic("heic", ispe(5_000, 10), ispe(10, 10)),
			"HEIF tall first": heic("heic", ispe(10, 5_000), ispe(10, 10)),
		}
		for _, order := range orders {
			cases["TIFF page last "+order.String()] = tiff(order, false, [2]uint32{10, 10}, [2]uint32{5_000, 5_000})
			cases["TIFF page first "+order.String()] = tiff(order, false, [2]uint32{5_000, 5_000}, [2]uint32{10, 10})
			cases["TIFF wide first "+order.String()] = tiff(order, false, [2]uint32{5_000, 10}, [2]uint32{10, 10})
		}
		for name, data := range cases {
			if safe(data) {
				t.Errorf("%s was taken", name)
			}
		}
	})

	step("a TIFF without a side is refused and one whose directories loop ends", func(t *testing.T) {
		data := tiff(binary.LittleEndian, false, [2]uint32{10, 10})
		binary.LittleEndian.PutUint16(data[10+12:], 999) // the second entry is no longer ImageLength
		if safe(data) {
			t.Error("a TIFF without a height was taken")
		}
		for _, order := range orders {
			loop := tiff(order, false, [2]uint32{10, 10})
			order.PutUint32(loop[len(loop)-4:], 8) // the next directory is itself
			safe(loop)                             // ends, either way
		}
	})

	step("a truncated HEIC or TIFF is refused at every cut", func(t *testing.T) {
		for _, whole := range [][]byte{
			heic("heic", ispe(90, 60)),
			tiff(binary.LittleEndian, false, [2]uint32{90, 60}),
			tiff(binary.BigEndian, true, [2]uint32{90, 60}),
		} {
			for cut := range len(whole) {
				if safe(whole[:cut]) {
					t.Errorf("%d of %d bytes were taken", cut, len(whole))
				}
			}
		}
	})

	step("hostile box sizes are refused and a walk through many boxes ends", func(t *testing.T) {
		good := heic("heic", ispe(10, 10))
		meta := bytes.Index(good, []byte("meta")) - 4
		for name, size := range map[string]uint32{"past the end": 0xFFFF_FFFF, "smaller than a header": 3, "64-bit": 1} {
			data := bytes.Clone(good)
			binary.BigEndian.PutUint32(data[meta:], size)
			if safe(data) {
				t.Errorf("%s was taken", name)
			}
		}
		last := bytes.Clone(good)
		binary.BigEndian.PutUint32(last[meta:], 0) // size 0: the box runs to the end
		if !safe(last) {
			t.Error("a last box of size 0 was refused")
		}
		many := append(bytes.Clone(good[:meta]), bytes.Repeat(box("free"), maxBoxes+1)...)
		if safe(append(many, good[meta:]...)) {
			t.Error("a photo behind more boxes than the walk reads was taken")
		}
	})

	step("the seeds and every cap hold the guard", func(t *testing.T) {
		for _, b := range photoSeeds() {
			checkPhoto(t, b)
		}
	})
}
