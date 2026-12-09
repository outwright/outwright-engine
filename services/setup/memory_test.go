// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
)

func TestTheMemoryRoundTripsThroughTheSecretStore(t *testing.T) {
	secrets := &fake.Secrets{}
	m := Memory{Kept: map[string]string{"accounts/password:pat@example.org": "abc"}, LeftOff: []string{"work@example.org"}}

	if err := m.Save(secrets); err != nil {
		t.Fatal(err)
	}
	if got := LoadMemory(secrets); !reflect.DeepEqual(got, m) {
		t.Errorf("loaded %+v", got)
	}
	// It is kept in the secret store and nowhere else.
	if keys := secrets.Keys(); !reflect.DeepEqual(keys, []string{MemoryKey}) {
		t.Errorf("keys %v", keys)
	}
}

func TestAMissingMemoryIsEmpty(t *testing.T) {
	if got := LoadMemory(&fake.Secrets{}); !reflect.DeepEqual(got, Memory{}) {
		t.Errorf("loaded %+v", got)
	}
}

func TestAnUnreadableMemoryIsEmpty(t *testing.T) {
	for _, held := range []string{"not json", `{"kept":{"a":1}}`,
		`{"leftOff":[` + strings.Repeat(`"a@example.org",`, maxMemoryEntries) + `"b@example.org"]}`} {
		secrets := &fake.Secrets{}
		mustSet(t, secrets, MemoryKey, held)
		if got := LoadMemory(secrets); !reflect.DeepEqual(got, Memory{}) {
			t.Errorf("%.20s: loaded %+v", held, got)
		}
		if _, ok := storedMemory(secrets); ok {
			t.Errorf("%.20s: read as held", held)
		}
	}
	if _, ok := storedMemory(&fake.Secrets{Err: errors.New("locked")}); ok {
		t.Error("a locked store read as empty")
	}
}

// memorySeeds are FuzzMemory's seeds, run as unit cases by TestMemorySeeds.
func memorySeeds(_ testing.TB, add func(held []byte)) {
	add([]byte(`{"kept":{"accounts/password:pat@example.org":"abc"},"leftOff":["work@example.org"]}`))
}

func TestMemorySeeds(t *testing.T) {
	memorySeeds(t, func(held []byte) { checkMemory(t, held) })
}

func checkMemory(t *testing.T, held []byte) {
	secrets := &fake.Secrets{}
	_ = secrets.Set(MemoryKey, model.NewSecret(string(held)))
	m, ok := storedMemory(secrets)
	if ok && (len(m.Kept) > maxMemoryEntries || len(m.LeftOff) > maxMemoryEntries) {
		t.Errorf("read %d and %d entries", len(m.Kept), len(m.LeftOff))
	}
}
