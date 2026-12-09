// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mailtest

import (
	"context"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/services/mail/writing"
)

// Protection is a build's protection for the tests: it opens every multipart/encrypted message as
// Inner with Facts, answers each requirement with a KeyMissingError naming Missing (when set) or a
// requirement of the kind asked, and seals every message as Sealed, to its recipients. With
// Default set it is set up for every account, a message naming no protection sent as it says.
type Protection struct {
	Inner   []byte
	Facts   *model.ProtectionFacts
	Missing []string
	Sealed  []byte
	Default *writing.Defaults
}

var _ mail.Protection = (*Protection)(nil)

// ID is "test".
func (p *Protection) ID() model.ProtectionID { return "test" }

// Opens is every multipart/encrypted message.
func (p *Protection) Opens(raw []byte) bool { return mime.IsEncryptedShape(raw) }

// Open is Inner with Facts.
func (p *Protection) Open(context.Context, model.Account, []byte) (model.OpenedMessage, error) {
	return model.OpenedMessage{Content: p.Inner, Facts: p.Facts}, nil
}

// Protect is Sealed, to the requirement's recipients, and as the owner's copy.
func (p *Protection) Protect(_ context.Context, _ model.Account, r mail.Request) (mail.Sealed, error) {
	return mail.Sealed{Submissions: []mail.Submission{{Wire: p.Sealed, Recipients: r.Requirement.Recipients}}, OwnCopy: p.Sealed}, nil
}

// ProtectDraft is Sealed.
func (p *Protection) ProtectDraft(context.Context, model.Account, []byte) ([]byte, bool) {
	return p.Sealed, true
}

// Requirement is a KeyMissingError naming Missing when set, else a requirement of the kind.
func (p *Protection) Requirement(_ context.Context, _ model.Account, sender string, kind model.ProtectionKind, recipients []string) (model.ProtectionRequirement, error) {
	if p.Missing != nil {
		return model.ProtectionRequirement{}, &model.KeyMissingError{Recipients: p.Missing}
	}
	return model.ProtectionRequirement{Protection: p.ID(), Recipients: recipients, Kind: kind}, nil
}

// Rank: set up for every account when Default is set, else for none.
func (p *Protection) Rank(context.Context, model.Account, string) (int, bool) {
	return 0, p.Default != nil
}

// Defaults is Default, when set.
func (p *Protection) Defaults(context.Context, model.Account, string, []string, bool) (writing.Defaults, bool) {
	if p.Default == nil {
		return writing.Defaults{}, false
	}
	return *p.Default, true
}

// Headers are none.
func (p *Protection) Headers(context.Context, model.Account, string) []mime.Header { return nil }

// Learn learns nothing.
func (p *Protection) Learn(context.Context, model.Account, model.OpenedMessage, model.FolderKind) bool {
	return false
}
