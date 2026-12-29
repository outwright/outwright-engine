// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// MaxAutoReplyMessage is the most bytes of an automatic reply's message.
const MaxAutoReplyMessage = 8 << 10

// AutoReplyMessage is an automatic reply's message as it may reach a server: valid UTF-8, CR LF
// and a lone CR made LF, every other control character but LF and tab dropped, and at most
// MaxAutoReplyMessage bytes, cut on a character's boundary.
func AutoReplyMessage(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\r\n", "\n")
	var b strings.Builder
	b.Grow(min(len(s), MaxAutoReplyMessage))
	for _, r := range s {
		switch {
		case r == '\r':
			r = '\n'
		case r == '\n' || r == '\t':
		case unicode.IsControl(r):
			continue
		}
		if b.Len()+utf8.RuneLen(r) > MaxAutoReplyMessage {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

// AutoReplyPath is the way an account's automatic replies reach its server (L73).
type AutoReplyPath string

const (
	// AutoReplyPathUndecided: not looked for yet, or the server did not answer.
	AutoReplyPathUndecided AutoReplyPath = ""
	// AutoReplyPathJMAPSieve: a region of the active script over JMAP for Sieve Scripts.
	AutoReplyPathJMAPSieve AutoReplyPath = "jmapSieve"
	// AutoReplyPathManageSieve: a region of the active script over ManageSieve.
	AutoReplyPathManageSieve AutoReplyPath = "manageSieve"
	// AutoReplyPathJMAPVacation: JMAP's VacationResponse.
	AutoReplyPathJMAPVacation AutoReplyPath = "jmapVacation"
	// AutoReplyPathGraph: Graph's automatic replies setting.
	AutoReplyPathGraph AutoReplyPath = "graph"
	// AutoReplyPathNone: the server offers no way; the setting is not shown.
	AutoReplyPathNone AutoReplyPath = "none"
)

// AutoReplyAudience is who gets a Microsoft account's automatic reply from outside its
// organization: "" for a path without the choice.
type AutoReplyAudience string

const (
	AutoReplyAudienceAll          AutoReplyAudience = "all"
	AutoReplyAudienceOrganization AutoReplyAudience = "organization"
	AutoReplyAudienceContacts     AutoReplyAudience = "contacts"
)

// AutoReplySetting is what the owner sets: on, the message, for Microsoft the audience and the
// message to people outside, and the period (zero Start and End: no period).
type AutoReplySetting struct {
	Enabled         bool              `json:"enabled"`
	Message         string            `json:"message"`
	ExternalMessage string            `json:"externalMessage,omitempty"`
	Audience        AutoReplyAudience `json:"audience,omitempty"`
	Start           time.Time         `json:"start"`
	End             time.Time         `json:"end"`
}

// HasPeriod is whether the setting runs only between Start and End.
func (s AutoReplySetting) HasPeriod() bool { return !s.Start.IsZero() && s.End.After(s.Start) }

// AutoReplies is an account's automatic replies as last read from its server, the owner's change
// not yet there laid over it. With SetElsewhere the setting is another app's reply where the path
// can tell it (Enabled false where it cannot); ReplacedByOther says Outwright's own was taken out
// for it. Refused is the server's reason for refusing the owner's last change, until the next
// read.
type AutoReplies struct {
	AutoReplySetting
	Path            AutoReplyPath `json:"path"`
	SetElsewhere    bool          `json:"setElsewhere,omitempty"`
	ReplacedByOther bool          `json:"replacedByOther,omitempty"`
	NeedsSignIn     bool          `json:"needsSignIn,omitempty"`
	CanSchedule     bool          `json:"canSchedule,omitempty"`
	CanAudience     bool          `json:"canAudience,omitempty"`
	Refused         string        `json:"refused,omitempty"`
	ReadAt          time.Time     `json:"readAt"`
	// Pending is an owner's change not yet on the server.
	Pending bool `json:"-"`
}

// SendingAt is whether replies go out at now: on, and now within the period when there is one.
func (a AutoReplies) SendingAt(now time.Time) bool {
	if !a.Enabled {
		return false
	}
	return !a.HasPeriod() || !now.Before(a.Start) && now.Before(a.End)
}
