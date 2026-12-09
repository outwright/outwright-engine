// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/outwright/outwright-engine/model"
)

// Why is why a push came to what it showed, for the journal a tester can send; its values are the
// Swift engine's. Never says what the mail was. Cases no longer given (WhyAllRead,
// WhyAlreadyAnnounced, WhyRestarted) stay so that older notes still read.
type Why string

const (
	// WhyFound: unseen mail above the mark; its sender and subject were shown.
	WhyFound Why = "found"
	// WhyNothingNew: nothing above the mark.
	WhyNothingNew Why = "nothingNew"
	// WhyAllRead: new mail above the mark, but all of it already read.
	WhyAllRead Why = "allRead"
	// WhyAlreadyAnnounced: new unseen mail another probe (or the app) had already announced.
	WhyAlreadyAnnounced Why = "alreadyAnnounced"
	// WhyRestarted: no usable mark; started again from now.
	WhyRestarted Why = "restarted"
	// WhyUnknownSubscription: the subscription belongs to no account any more.
	WhyUnknownSubscription Why = "unknownSubscription"
	// WhySignInFailed: the server refused to sign the account in, or could not be reached for it.
	WhySignInFailed Why = "signInFailed"
	// WhyServerFailed: the server failed after signing in.
	WhyServerFailed Why = "serverFailed"
	// WhyOutOfTime: the budget ran out before the server answered.
	WhyOutOfTime Why = "outOfTime"
)

// whyCodes is each Why as the journal's code.
var whyCodes = map[Why]string{WhyFound: "found", WhyNothingNew: "nothing_new", WhyAllRead: "all_read",
	WhyAlreadyAnnounced: "already_announced", WhyRestarted: "restarted", WhyUnknownSubscription: "unknown_subscription",
	WhySignInFailed: "sign_in_failed", WhyServerFailed: "server_failed", WhyOutOfTime: "out_of_time"}

// code is the why as the journal's code, "" for one that is none of ours.
func (w Why) code() string { return whyCodes[w] }

// Shown is what the notification iOS showed carried.
type Shown string

const (
	// ShownDetails: the extension's sender and subject, or "N new messages".
	ShownDetails Shown = "details"
	// ShownPlain: the push's own generic text.
	ShownPlain Shown = "plain"
)

// Journal is where a push's note is kept: the diagnostics journal (diagnostics.Journal).
type Journal interface {
	NotePush(account model.AccountID, code string)
}

// NoticeLog notes what the notification extension found for each push, and why, in the
// diagnostics journal: the account (the subscription's fingerprint when no account has it), the
// reason and what iOS was handed, as one code, never the mail.
type NoticeLog struct {
	Journal Journal
}

// unknownNote is the code of a note whose why or shown is none of ours.
const unknownNote = "unknown"

// Note notes one push of subscription for account ("" when no account has it).
func (l NoticeLog) Note(account model.AccountID, subscription string, why Why, shown Shown) {
	if l.Journal == nil {
		return
	}
	code := why.code()
	switch shown {
	case "":
	case ShownDetails, ShownPlain:
		if code != "" {
			code += "." + string(shown)
		}
	default:
		code = ""
	}
	if code == "" {
		code = unknownNote
	}
	if account == "" {
		account = model.AccountID(Fingerprint(subscription))
	}
	l.Journal.NotePush(account, code)
}

// Fingerprint tells a subscription apart without naming it: the first 8 hex digits of its id's
// SHA-256, the same the relay logs, so one push can be followed through both logs.
func Fingerprint(subscriptionID string) string {
	sum := sha256.Sum256([]byte(subscriptionID))
	return hex.EncodeToString(sum[:4])
}
