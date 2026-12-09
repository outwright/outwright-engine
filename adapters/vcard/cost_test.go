// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package vcard

import (
	"runtime"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/ical"
)

// Writing a card with many parameter values allocates in proportion to its bytes.
func TestACardOfEmptyParameterValuesWritesCheaply(t *testing.T) {
	card := Card{Version: "4.0", Properties: []Property{
		{Name: "X-A", Params: []ical.Parameter{{Name: "A", Values: make([]string, 200_000)}}, Value: strings.Repeat(",", 50_000)},
	}}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	out := Write(card)
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("%d bytes written, %d MB allocated", len(out), allocated>>20)
	if allocated > 40<<20 {
		t.Errorf("%d MB allocated", allocated>>20)
	}
}
