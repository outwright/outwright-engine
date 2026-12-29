// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package jmap

import (
	"testing"
	"unicode/utf8"
)

func FuzzSieveScripts(f *testing.F) {
	f.Add([]byte(`{"state":"3","list":[{"id":"S1","name":"outwright","blobId":"B1","isActive":true},` +
		`{"id":"bad id","name":"x","blobId":"B2"},{"id":"S2","name":"","blobId":"B3"},{"id":"S3","name":"y","blobId":""}]}`))
	f.Add([]byte(`{"list":null}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		list, state, err := readSieveScripts(b)
		if err != nil {
			return
		}
		if len(list) > maxSieveScripts || len(state) > maxString {
			t.Fatalf("%d scripts, state %d bytes", len(list), len(state))
		}
		active := 0
		for _, s := range list {
			if !validID(s.ID) || !validID(s.BlobID) || len(s.Name) > maxString || !utf8.ValidString(s.Name) {
				t.Fatalf("script %+v", s)
			}
			if s.IsActive {
				active++
			}
		}
		if active > 1 {
			t.Fatalf("%d active scripts", active)
		}
	})
}

func FuzzSieveSet(f *testing.F) {
	f.Add([]byte(`{"created":{"s":{"id":"S1"}},"notUpdated":{"S2":{"type":"invalidSieve"}}}`))
	f.Add([]byte(`{"error":{"type":"invalidSieve","description":"line 1"}}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		_ = readSieveSet(b, "s")
		_ = readSieveValidate(b)
	})
}
