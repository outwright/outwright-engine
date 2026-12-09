// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"encoding/json"
	"slices"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
)

// MemoryKey is the secret store's key for what bringing a setup here remembers.
const MemoryKey = "setup/memory"

// maxMemoryEntries is the most entries of either kind read: far more than anyone has accounts.
const maxMemoryEntries = 4_096

// Memory is what bringing a setup here remembers for the next time: the differences the owner
// kept this device's for, by their state, so they are not asked again until either side changes;
// and the accounts the owner left off this device. Kept in the secret store only: a state can be
// derived from a password.
type Memory struct {
	// Kept is "<part>/<id>" of a difference to the state the owner kept this device's at.
	Kept map[string]string `json:"kept"`
	// LeftOff is the addresses, lower-cased and sorted, of accounts not brought to this device.
	LeftOff []string `json:"leftOff"`
}

func memoryKey(d Difference) string { return d.Part + "/" + d.ID }

// isKept is whether the owner kept this device's for the difference as it is now.
func (m Memory) isKept(d Difference) bool {
	return d.State != "" && m.Kept[memoryKey(d)] == d.State
}

// LoadMemory is what the secret store holds; empty when there is nothing, it cannot be read, or
// it is too large.
func LoadMemory(secrets platform.Secrets) Memory {
	m, _ := storedMemory(secrets)
	return m
}

// storedMemory is what the secret store holds, empty when it holds nothing; false when it holds
// something that cannot be read (the store refused, or it is out of shape or too large), which is
// then never written over.
func storedMemory(secrets platform.Secrets) (Memory, bool) {
	held, ok, err := secrets.Get(MemoryKey)
	if err != nil {
		return Memory{}, false
	}
	if !ok {
		return Memory{}, true
	}
	var m Memory
	if json.Unmarshal([]byte(held.Reveal()), &m) != nil || len(m.Kept) > maxMemoryEntries || len(m.LeftOff) > maxMemoryEntries {
		return Memory{}, false
	}
	return m, true
}

// Save keeps m in the secret store, in place of what was there.
func (m Memory) Save(secrets platform.Secrets) error {
	m.LeftOff = slices.Compact(slices.Sorted(slices.Values(m.LeftOff)))
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return secrets.Set(MemoryKey, model.NewSecret(string(data)))
}
