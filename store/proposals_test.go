// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"github.com/outwright/outwright-engine/model"
)

func proposalAt(day, hour int) model.EventProposal {
	return model.EventProposal{Start: model.UTCTime(utc(2026, 12, day, hour)), End: model.UTCTime(utc(2026, 12, day, hour+1)), Note: "Later?"}
}

func (f *inviteFixture) take(id model.EventID, p Proposal) bool {
	f.t.Helper()
	ok, err := f.s.TakeProposal(ctx, id, p)
	f.must(err)
	return ok
}

func (f *inviteFixture) proposals(id model.EventID) []Proposal {
	f.t.Helper()
	got, err := f.s.Proposals(ctx, id)
	f.must(err)
	return got
}
