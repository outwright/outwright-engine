// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package store

import "testing"

// The randomized model tests, each over a seed the fuzzer picks and more changes than the unit
// test makes.

func FuzzConversationsMatchARecount(f *testing.F) {
	addSeeds(f, 11)
	f.Fuzz(func(t *testing.T, seed uint64) { conversationsMatchARecount(t, seed, 200) })
}

func FuzzListAsToday(f *testing.F) {
	addSeeds(f, 5)
	f.Fuzz(func(t *testing.T, seed uint64) { listAsToday(t, seed, 200) })
}

func FuzzTwoInboxesListAsToday(f *testing.F) {
	addSeeds(f, 23)
	f.Fuzz(func(t *testing.T, seed uint64) { twoInboxesListAsToday(t, seed, 200) })
}

func FuzzPeopleMatchARecount(f *testing.F) {
	addSeeds(f, 21)
	f.Fuzz(func(t *testing.T, seed uint64) { peopleMatchARecount(t, seed, 200) })
}

func FuzzExtraCopyMatchesOneCopy(f *testing.F) {
	addSeeds(f, 22)
	f.Fuzz(func(t *testing.T, seed uint64) { extraCopyMatchesOneCopy(t, seed, 200) })
}

func FuzzPeopleAndCopiesFillWhileMailChanges(f *testing.F) {
	addSeeds(f, 23)
	f.Fuzz(func(t *testing.T, seed uint64) { peopleAndCopiesFillWhileMailChanges(t, seed, 300) })
}

func FuzzChangesMadeTogetherLeaveWhatOneByOneLeaves(f *testing.F) {
	addSeeds(f, 40)
	for _, seed := range []uint64{43, 44, 45} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, seed uint64) { changesMadeTogetherLeaveWhatOneByOneLeaves(t, seed, 90) })
}

func FuzzListDuringFill(f *testing.F) {
	addSeeds(f, 3)
	f.Fuzz(func(t *testing.T, seed uint64) { listDuringFill(t, seed, 200) })
}

// addSeeds adds the unit test's seed and the two after it to the corpus.
func addSeeds(f *testing.F, seed uint64) {
	for i := range uint64(3) {
		f.Add(seed + i)
	}
}
