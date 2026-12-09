// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import "github.com/outwright/outwright-engine/adapters/vcard"

// MaxPhotoBytes is the largest photo a contact keeps.
const MaxPhotoBytes = vcard.MaxPhotoBytes

// SafePhoto is data when it reads as an image no larger than vcard.MaxPhotoSide either way, else
// nil: a contact's inline photo is hostile, and one claiming more pixels than a picture of a
// person needs (a decompression bomb) is never decoded. Only the header is read.
func SafePhoto(data []byte) []byte {
	if len(data) == 0 || !vcard.SafePhoto(data) {
		return nil
	}
	return data
}
