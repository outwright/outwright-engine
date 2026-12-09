// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

// reporting keeps what a removal reports.
type reporting struct{ got []RemoveProgress }

func (*reporting) Progress(string) {}
func (*reporting) Ask(context.Context, protocol.Ask) (protocol.Answer, error) {
	return protocol.Answer{}, nil
}
func (r *reporting) Report(_ string, payload any) {
	if p, ok := payload.(RemoveProgress); ok {
		r.got = append(r.got, p)
	}
}

// A removal's steps come quicker than a client needs them: the first is reported, those soon after
// it are not, and the last, all deleted, always is.
func TestARemovalReportsItsStartAndItsEnd(t *testing.T) {
	sink := &reporting{}
	tell := removeReporter(sink)
	for done := 0; done <= 1000; done += 100 {
		tell(done, 1000)
	}
	want := []RemoveProgress{{Deleted: 0, Total: 1000}, {Deleted: 1000, Total: 1000}}
	if len(sink.got) != len(want) || sink.got[0] != want[0] || sink.got[1] != want[1] {
		t.Errorf("reported %+v, want %+v", sink.got, want)
	}
}
