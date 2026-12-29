// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// The mailbox's automatic replies (mailboxSettings.automaticRepliesSetting), read and changed
// with MailboxSettings.ReadWrite: without it, ErrAccessDenied.

const (
	autoRepliesPath = "me/mailboxSettings/automaticRepliesSetting"
	mailboxSettings = "me/mailboxSettings"
	// maxReplyHTML is the longest reply message kept.
	maxReplyHTML = 256 << 10
	// graphDateTime is a dateTimeTimeZone's dateTime as written; read, its fraction is optional.
	graphDateTime     = "2006-01-02T15:04:05.0000000"
	graphDateTimeRead = "2006-01-02T15:04:05.9999999"
)

// AutomaticReplies is the mailbox's automatic replies.
type AutomaticReplies struct {
	Status, ExternalAudience, InternalHTML, ExternalHTML string
	Start, End                                           time.Time
}

// AutomaticRepliesPatch is a change to the automatic replies: a nil message and a zero time are
// not sent, so what the server holds for them stays.
type AutomaticRepliesPatch struct {
	Status, ExternalAudience   string
	InternalHTML, ExternalHTML *string
	Start, End                 time.Time
}

// AutomaticReplies is the mailbox's automatic replies.
func (c *Client) AutomaticReplies(ctx context.Context) (AutomaticReplies, error) {
	data, err := c.call(ctx, http.MethodGet, autoRepliesPath, nil)
	if err != nil {
		return AutomaticReplies{}, err
	}
	return parseAutomaticReplies(data)
}

// SetAutomaticReplies changes the mailbox's automatic replies by p; times are written in UTC.
func (c *Client) SetAutomaticReplies(ctx context.Context, p AutomaticRepliesPatch) error {
	set := map[string]any{}
	if p.Status != "" {
		set["status"] = p.Status
	}
	if p.ExternalAudience != "" {
		set["externalAudience"] = p.ExternalAudience
	}
	if p.InternalHTML != nil {
		set["internalReplyMessage"] = *p.InternalHTML
	}
	if p.ExternalHTML != nil {
		set["externalReplyMessage"] = *p.ExternalHTML
	}
	for key, at := range map[string]time.Time{"scheduledStartDateTime": p.Start, "scheduledEndDateTime": p.End} {
		if !at.IsZero() {
			set[key] = map[string]any{"dateTime": at.UTC().Format(graphDateTime), "timeZone": "UTC"}
		}
	}
	_, err := c.call(ctx, http.MethodPatch, mailboxSettings, map[string]any{"automaticRepliesSetting": set})
	return err
}

// wireDateTime is Graph's dateTimeTimeZone.
type wireDateTime struct {
	DateTime string `json:"dateTime"`
	TimeZone string `json:"timeZone"`
}

// at is the instant, zero when it is none: in an IANA zone or a Windows one (CLDR's table, as
// Outlook saves it); a zone neither names is read as UTC.
func (w *wireDateTime) at() time.Time {
	if w == nil || w.DateTime == "" {
		return time.Time{}
	}
	zone := time.UTC
	if w.TimeZone != "" && w.TimeZone != "UTC" && len(w.TimeZone) <= 64 {
		if r := model.ResolveZone(w.TimeZone, nil); r.Kind == model.ZoneIANA {
			if l, err := time.LoadLocation(r.IANA); err == nil {
				zone = l
			}
		}
	}
	t, err := time.ParseInLocation(graphDateTimeRead, w.DateTime, zone)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// parseAutomaticReplies reads an automaticRepliesSetting.
func parseAutomaticReplies(data []byte) (AutomaticReplies, error) {
	var w struct {
		Status           string        `json:"status"`
		ExternalAudience string        `json:"externalAudience"`
		Internal         string        `json:"internalReplyMessage"`
		External         string        `json:"externalReplyMessage"`
		Start            *wireDateTime `json:"scheduledStartDateTime"`
		End              *wireDateTime `json:"scheduledEndDateTime"`
	}
	if json.Unmarshal(data, &w) != nil {
		return AutomaticReplies{}, fail(KindMalformed)
	}
	return AutomaticReplies{Status: clipText(w.Status, 32), ExternalAudience: clipText(w.ExternalAudience, 32),
		InternalHTML: clipText(w.Internal, maxReplyHTML), ExternalHTML: clipText(w.External, maxReplyHTML),
		Start: w.Start.at(), End: w.End.at()}, nil
}

// clipText is s cut to at most n bytes on a character's boundary.
func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}
