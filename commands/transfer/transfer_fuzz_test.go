// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package transfer

import "testing"

// FuzzTransfers: any run of offers and begins, under small limits, keeps the downloads and uploads
// held within them and the counters equal to what is held.
func FuzzTransfers(f *testing.F) {
	f.Add([]byte{1, 10, 2, 5, 1, 200, 2, 255, 2, 1})
	f.Add([]byte{})
	f.Add([]byte{2, 0, 2, 0, 2, 0, 2, 0, 2, 0, 2, 0})
	f.Fuzz(func(t *testing.T, ops []byte) {
		ts := New()
		ts.limits = limits{held: 3, heldBytes: 100, uploads: 5, uploadBytes: 150}
		for i := 0; i+1 < len(ops); i += 2 {
			size := int(ops[i+1])
			if ops[i]%2 == 0 {
				ts.Offer(make([]byte, size))
			} else {
				_, _ = ts.begin("conn"+string('a'+rune(ops[i]%3)), size)
			}
			ts.mu.Lock()
			downloads, bytes, uploads, upBytes := 0, 0, 0, 0
			for _, f := range ts.held {
				if f.download {
					downloads++
					bytes += f.size
				} else {
					uploads++
					upBytes += f.size
				}
			}
			counted, countedBytes := ts.downloads, ts.bytes
			ts.mu.Unlock()
			if downloads != counted || bytes != countedBytes {
				t.Fatalf("counted %d downloads and %d bytes, hold %d and %d", counted, countedBytes, downloads, bytes)
			}
			if downloads > 3 || uploads > 5 || upBytes > 150 {
				t.Fatalf("held %d downloads, %d uploads of %d bytes", downloads, uploads, upBytes)
			}
		}
	})
}
