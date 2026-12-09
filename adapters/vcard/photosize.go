// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package vcard

import (
	"bytes"
	"encoding/binary"
	"image"
	"slices"
)

// The size a photo claims, read from its header without decoding it. Besides what Go's image
// package reads (PNG, JPEG, GIF), the app reads HEIC and TIFF, so their headers are read here: a
// HEIF file's `ispe` properties (ISO/IEC 23008-12) and a TIFF's ImageWidth and ImageLength.

const (
	// maxBoxes is how many boxes one level of a HEIF file may hold before the walk gives up.
	maxBoxes = 64
	// maxIFDs is how many image directories of a TIFF are read; a chain that loops ends here.
	maxIFDs = 16
)

// heifBrands are the ftyp brands of HEIF still images.
var heifBrands = []string{"heic", "heix", "heim", "heis", "hevc", "hevx", "hevm", "hevs", "mif1", "msf1"}

// photoSize is the largest width and height the photo claims: of every image a HEIF or TIFF file
// holds (its tiles, thumbnails and pages too), so none of them is past what the guard sees. False
// for bytes it cannot read, or a side of zero.
func photoSize(data []byte) (width, height int, ok bool) {
	switch {
	case len(data) >= 8 && string(data[4:8]) == "ftyp":
		return heifSize(data)
	case bytes.HasPrefix(data, []byte("II*\x00")) || bytes.HasPrefix(data, []byte("MM\x00*")):
		return tiffSize(data)
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width < 1 || config.Height < 1 {
		return 0, 0, false
	}
	return config.Width, config.Height, true
}

// boxes calls visit with the type and body of each ISOBMFF box in data, in order; false for a box
// whose size does not fit, more than maxBoxes, or visit saying false.
func boxes(data []byte, visit func(kind string, body []byte) bool) bool {
	for n := 0; len(data) > 0; n++ {
		if n == maxBoxes || len(data) < 8 {
			return false
		}
		size, header := uint64(binary.BigEndian.Uint32(data)), uint64(8)
		switch size {
		case 0: // to the end
			size = uint64(len(data))
		case 1: // a 64-bit size follows the type
			if len(data) < 16 {
				return false
			}
			size, header = binary.BigEndian.Uint64(data[8:]), 16
		}
		if size < header || size > uint64(len(data)) {
			return false
		}
		if !visit(string(data[4:8]), data[header:size]) {
			return false
		}
		data = data[size:]
	}
	return true
}

// child is the body of the first box of kind in data; false when there is none or data does not
// read as boxes.
func child(data []byte, kind string) ([]byte, bool) {
	var found []byte
	ok := boxes(data, func(k string, body []byte) bool {
		if k == kind && found == nil {
			found = body
		}
		return true
	})
	return found, ok && found != nil
}

// heifSize reads a HEIF file's ftyp, then the ispe properties in meta/iprp/ipco.
func heifSize(data []byte) (width, height int, ok bool) {
	first := true
	isHEIF, sized, valid := false, false, true
	walked := boxes(data, func(kind string, body []byte) bool {
		if first {
			first = false
			if kind != "ftyp" || len(body) < 8 {
				return false
			}
			brands := [][]byte{body[:4]}
			for rest := body[8:]; len(rest) >= 4; rest = rest[4:] {
				brands = append(brands, rest[:4])
			}
			isHEIF = slices.ContainsFunc(brands, func(b []byte) bool { return slices.Contains(heifBrands, string(b)) })
			return isHEIF
		}
		if kind != "meta" || len(body) < 4 {
			return true
		}
		iprp, ok := child(body[4:], "iprp")
		if !ok {
			return false
		}
		ipco, ok := child(iprp, "ipco")
		if !ok {
			return false
		}
		return boxes(ipco, func(kind string, body []byte) bool {
			if kind != "ispe" {
				return true
			}
			if len(body) < 12 {
				return false
			}
			w, h := int(binary.BigEndian.Uint32(body[4:])), int(binary.BigEndian.Uint32(body[8:]))
			valid = valid && w >= 1 && h >= 1
			width, height, sized = max(width, w), max(height, h), true
			return true
		})
	})
	if !walked || !isHEIF || !sized || !valid {
		return 0, 0, false
	}
	return width, height, true
}

// tiffSize reads ImageWidth (256) and ImageLength (257) from each image directory of a TIFF.
func tiffSize(data []byte) (width, height int, ok bool) {
	var order binary.ByteOrder = binary.LittleEndian
	if data[0] == 'M' {
		order = binary.BigEndian
	}
	if len(data) < 8 {
		return 0, 0, false
	}
	offset := uint64(order.Uint32(data[4:]))
	for n := 0; offset != 0; n++ {
		if n == maxIFDs || offset+2 > uint64(len(data)) {
			return 0, 0, false
		}
		count := uint64(order.Uint16(data[offset:]))
		start := offset + 2
		end := start + count*12
		if end+4 > uint64(len(data)) {
			return 0, 0, false
		}
		w, h := 0, 0
		for entry := start; entry < end; entry += 12 {
			tag, kind := order.Uint16(data[entry:]), order.Uint16(data[entry+2:])
			if tag != 256 && tag != 257 {
				continue
			}
			value := 0
			switch {
			case order.Uint32(data[entry+4:]) != 1:
				return 0, 0, false
			case kind == 3: // SHORT
				value = int(order.Uint16(data[entry+8:]))
			case kind == 4: // LONG
				value = int(order.Uint32(data[entry+8:]))
			default:
				return 0, 0, false
			}
			if tag == 256 {
				w = value
			} else {
				h = value
			}
		}
		if w < 1 || h < 1 {
			return 0, 0, false
		}
		width, height = max(width, w), max(height, h)
		offset = uint64(order.Uint32(data[end:]))
	}
	return width, height, width > 0
}
