// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// An import is the background's, though the command that runs it is the owner's change: none of
// its writes goes before the owner's own.
func TestAnImportIsTheBackgrounds(t *testing.T) {
	file, generated, _, err := sender(t).exchange().ExportTyped(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	here := newDevice(t)
	var mu sync.Mutex
	var writes, first int
	here.store.WatchGate(func(e store.GateEvent) {
		if e.Leave {
			return
		}
		mu.Lock()
		writes++
		if e.First {
			first++
		}
		mu.Unlock()
	})
	defer here.store.WatchGate(nil)
	if _, err := here.exchange().ImportTyped(model.OwnerFirst(context.Background()), file, generated, &scripted{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if writes == 0 || first != 0 {
		t.Errorf("%d of the import's %d writes were the owner's", first, writes)
	}
}
