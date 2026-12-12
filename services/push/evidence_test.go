// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// missedRig is push on for the rig's account with its Inbox, the relay having lost the device, and
// an unread message that came a minute after push was switched on: the Inbox's id is answered.
func missedRig(t *testing.T) (*rig, *mailServer, model.FolderID) {
	t.Helper()
	g, refresh, server, _ := pushedRig(t)
	inbox := refresh.inbox[g.account.ID]
	g.clock.advance(time.Minute)
	if _, err := g.store.UpsertMessages(ctx, inbox, []model.MessageRow{g.mailAt(100, "no push came")}); err != nil {
		t.Fatal(err)
	}
	g.relay.forgetDevices()
	return g, server, inbox
}

// Mail that came without a push, found when the engine fetched the Inbox anyway, has the account's
// push made again, in the background.
func TestMailWithoutAPushRepairsTheAccount(t *testing.T) {
	g, server, inbox := missedRig(t)
	g.clock.advance(10 * time.Minute)
	old := g.registration(g.account.ID).Subscription
	g.service.MailAdded(g.account.ID, inbox, 1)
	wait.Until(t, "push made again", func() bool {
		regs := g.registrations()
		return len(regs) == 1 && regs[0].Subscription != old && g.relay.subscriptions()[regs[0].Subscription]
	})
	g.service.Close()
	expectActive(t, g, server, []model.AccountID{g.account.ID})
}

// Mail younger than the grace may still have its push on the way: nothing is asked of the relay.
func TestFreshMailIsNoEvidence(t *testing.T) {
	g, _, inbox := missedRig(t)
	g.clock.advance(time.Minute)
	before := g.relay.requestCount()
	if g.service.evidence(ctx, g.account.ID, inbox) || g.relay.requestCount() != before {
		t.Fatal("checked")
	}
}

// However often mail comes, an account is checked at most once an hour.
func TestEvidenceIsCheckedAtMostHourly(t *testing.T) {
	g, _, inbox := missedRig(t)
	g.clock.advance(10 * time.Minute)
	if !g.service.evidence(ctx, g.account.ID, inbox) {
		t.Fatal("not checked")
	}
	g.relay.forgetDevices()
	g.clock.advance(10 * time.Minute)
	if g.service.evidence(ctx, g.account.ID, inbox) {
		t.Fatal("checked again within the hour")
	}
	g.clock.advance(EvidenceEvery)
	if _, err := g.store.UpsertMessages(ctx, inbox, []model.MessageRow{g.mailAt(101, "nor this one")}); err != nil {
		t.Fatal(err)
	}
	g.clock.advance(10 * time.Minute)
	if !g.service.evidence(ctx, g.account.ID, inbox) {
		t.Fatal("new mail not checked after the hour")
	}
}

// Without this launch's token nothing could be made again: no check, and the hour is not used up.
func TestEvidenceNeedsThisLaunchsToken(t *testing.T) {
	g, _, inbox := missedRig(t)
	g.clock.advance(10 * time.Minute)
	if g.relaunched().evidence(ctx, g.account.ID, inbox) {
		t.Fatal("checked without a token")
	}
	if !g.service.evidence(ctx, g.account.ID, inbox) {
		t.Fatal("the hour was used up")
	}
}

// The check never moves the pushes' mark: a late push still announces its mail.
func TestEvidenceLeavesTheMarkAlone(t *testing.T) {
	g, _, inbox := missedRig(t)
	g.clock.advance(10 * time.Minute)
	g.service.evidence(ctx, g.account.ID, inbox)
	rows, err := g.store.ClaimNewInbox(ctx, g.account.ID, store.MarkPushes, g.clock.Now())
	if err != nil || len(rows) != 1 {
		t.Fatalf("claimed %v %v", rows, err)
	}
}

// Mail added to another folder is no sign of a missed push.
func TestOtherFoldersAreNoEvidence(t *testing.T) {
	g, _, _ := missedRig(t)
	g.must(g.store.ReplaceFolders(ctx, g.account.ID, []model.Folder{
		{Account: g.account.ID, Path: "INBOX", Name: "Inbox", Kind: model.FolderInbox, UIDValidity: 1},
		{Account: g.account.ID, Path: "Lists", Name: "Lists", UIDValidity: 1}}))
	folders, err := g.store.Folders(ctx, g.account.ID)
	g.must(err)
	g.clock.advance(10 * time.Minute)
	for _, f := range folders {
		if f.Kind != model.FolderInbox && g.service.evidence(ctx, g.account.ID, f.ID) {
			t.Fatal("checked for another folder")
		}
	}
}
