// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"testing"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail/writing"
)

// draftFrom is a local draft written from the address from.
func (h *harness) draftFrom(from mime.Address) model.MessageID {
	h.t.Helper()
	b, err := mime.Write(mime.Outgoing{From: from, To: []mime.Address{{Email: "bo@example.org"}}, Subject: "Plans",
		TextBody: "See you at noon", Date: fixedNow, MessageID: "alias1@example.org"}, true)
	must(h.t, err)
	return h.localDraft(0, b, "alias1@example.org")
}

func (h *harness) withAlias(list ...model.SenderAddress) {
	h.t.Helper()
	h.account.Addresses = list
	must(h.t, h.store.SaveAccount(ctx(), h.account))
}

func TestSendUsesDraftFrom(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.withAlias(model.SenderAddress{Email: "info@example.org", Name: "Info"})
	s := h.synced()
	h.enqueue(model.Send(h.draftFrom(mime.Address{Name: "Info", Email: "INFO@example.org"})))
	must(t, s.RunActions(ctx()))
	received := h.smtp.Received()
	if len(received) != 1 || received[0].From != "info@example.org" {
		t.Fatalf("received %+v", received)
	}
	m, err := mime.ParseHeaders(received[0].Data, mime.DefaultLimits())
	must(t, err)
	if len(m.From) != 1 || m.From[0].Email != "info@example.org" || m.From[0].Name != "Info" {
		t.Fatalf("from %+v", m.From)
	}
}

func TestSendFromTheAccountsOwnAddress(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	h.enqueue(model.Send(h.draftFrom(mime.Address{Email: h.account.Email})))
	must(t, s.RunActions(ctx()))
	received := h.smtp.Received()
	if len(received) != 1 || received[0].From != h.account.Email {
		t.Fatalf("received %+v", received)
	}
	m, err := mime.ParseHeaders(received[0].Data, mime.DefaultLimits())
	must(t, err)
	if len(m.From) != 1 || m.From[0].Name != "Göran" {
		t.Fatalf("from %+v", m.From)
	}
}

func TestSendFromAnAddressNoLongerTheAccountsIsRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	id := h.draftFrom(mime.Address{Email: "gone@example.org"})
	h.enqueue(model.Send(id))
	_ = s.RunActions(ctx())
	if row, _ := h.message(id); row.NotSent != model.SenderUnknown || len(h.smtp.Received()) != 0 {
		t.Fatalf("not sent %q, received %d", row.NotSent, len(h.smtp.Received()))
	}
}

func TestAKeptDraftShowsItsSender(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.withAlias(model.SenderAddress{Email: "info@example.org", Name: "Info"})
	h.synced()
	c, _ := h.coordinator(func(*CoordinatorConfig) {})
	d, err := c.Compose(ctx(), writing.Request{Kind: writing.KindNew, Sender: "info@example.org", To: []string{"bo@example.org"}}, 0)
	must(t, err)
	id, err := c.KeepDraft(ctx(), d, false)
	must(t, err)
	if row, _ := h.message(id); row.From != (model.Address{Name: "Info", Email: "info@example.org"}) {
		t.Fatalf("from %+v", row.From)
	}
}
