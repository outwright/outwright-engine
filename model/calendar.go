// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"strings"
	"time"
	"unicode"
)

// CalendarID is a calendar's id in the store.
type CalendarID int64

// EventID is an event series' id in the store.
type EventID int64

// CalendarInfo is one calendar.
type CalendarInfo struct {
	ID CalendarID `json:"id"`
	// AccountID is the account whose server holds the calendar; empty for a subscribed calendar,
	// which belongs to no account.
	AccountID AccountID `json:"accountID,omitempty"`
	Href      string    `json:"href"`
	Name      string    `json:"name"`
	// Color is 0xRRGGBB.
	Color      int  `json:"color"`
	IsReadOnly bool `json:"isReadOnly,omitempty"`
	IsDefault  bool `json:"isDefault,omitempty"`
}

// SubscriptionFailure is why a subscribed calendar's last fetch failed.
type SubscriptionFailure string

// The ways a fetch fails.
const (
	// FailureUnreachable: no connection, or TLS failed.
	FailureUnreachable SubscriptionFailure = "unreachable"
	// FailureUnshared: 401 or 403, the calendar is no longer shared.
	FailureUnshared SubscriptionFailure = "unshared"
	// FailureUnpublished: 404 or 410, the calendar is no longer published.
	FailureUnpublished SubscriptionFailure = "unpublished"
	// FailureNotCalendar: the answer is not iCalendar.
	FailureNotCalendar SubscriptionFailure = "notCalendar"
	// FailureTooLarge: the answer is past a cap.
	FailureTooLarge SubscriptionFailure = "tooLarge"
	// FailureServer: any other answer from the server.
	FailureServer SubscriptionFailure = "server"
	// FailureNoAddress: the secret store holds no address for it.
	FailureNoAddress SubscriptionFailure = "noAddress"
)

// CalendarSubscription is a calendar read from a published iCalendar address: read-only, of an
// account the owner picked. The address itself is in the secret store under Key; only its host
// is here.
type CalendarSubscription struct {
	Calendar  CalendarInfo        `json:"calendar"`
	Key       string              `json:"key"`
	Host      string              `json:"host"`
	FetchedAt *time.Time          `json:"fetchedAt,omitempty"`
	Failure   SubscriptionFailure `json:"failure,omitempty"`
	// NameFromFeed: the calendar's name is the one its feed gave, someone else's text, until the
	// owner names it.
	NameFromFeed bool `json:"nameFromFeed,omitempty"`
}

// CalendarPalette is the colours a calendar the server gave none for is given.
var CalendarPalette = []int{0x2F6FDB, 0xD9534F, 0x2E9E6B, 0xE08A1E, 0x8E5BD0, 0x1B9AAA, 0xC2478A, 0x7A8B3A}

// PaletteColor is the colour of a calendar the server gave none for: FNV-1a 64 of the account's
// id (uppercased, as the app writes a UUID; none for a subscribed calendar) and the href, so the
// same on every run and as the app gives it.
func PaletteColor(account AccountID, href string) int {
	hash := uint64(0xcbf29ce484222325)
	for _, b := range []byte(strings.ToUpper(string(account)) + href) {
		hash = (hash ^ uint64(b)) * 0x100000001b3
	}
	return CalendarPalette[hash%uint64(len(CalendarPalette))]
}

// CopyOrigin is who wrote a calendar object: the server (its own scheduling put an invitation
// there, or another client did) or this app (from an invitation in mail).
type CopyOrigin string

// The writers of a calendar object.
const (
	OriginServer CopyOrigin = "server"
	OriginApp    CopyOrigin = "app"
)

// CalendarEvent is one occurrence of an event as the views draw it.
type CalendarEvent struct {
	// ID is the series' id: every occurrence of a series shares it.
	ID         EventID    `json:"id"`
	CalendarID CalendarID `json:"calendarID"`
	// AccountID is empty for an event of a subscribed calendar, which belongs to no account.
	AccountID  AccountID  `json:"accountID,omitempty"`
	Occurrence Occurrence `json:"occurrence"`
	IsSeries   bool       `json:"isSeries,omitempty"`
	IsEditable bool       `json:"isEditable,omitempty"`
	// IsTentative is from IsTentative only: it drives the striped drawing.
	IsTentative bool `json:"isTentative,omitempty"`
	// Conflict is the owner's version, held beside the server's after a conflict: the last of the
	// held changes.
	Conflict *EventEdit `json:"conflict,omitempty"`
	// ConflictChanges is how many of the owner's changes the conflict holds; Apply again sends
	// them all, in order.
	ConflictChanges int  `json:"conflictChanges,omitempty"`
	ChangeFailed    bool `json:"changeFailed,omitempty"`
	// ReplyFailed: the server took the owner's answer, but its reply mail could not be queued (no
	// Drafts folder); ChangeFailed is set too, and Retry queues the answer again.
	ReplyFailed bool `json:"replyFailed,omitempty"`
	// Origin is who wrote the calendar object.
	Origin CopyOrigin `json:"origin,omitempty"`
	// IsCancelled is STATUS:CANCELLED: the organiser called it off.
	IsCancelled bool `json:"isCancelled,omitempty"`
	// IsInvitation is from IsInvitation only: the owner may answer it, not change it.
	IsInvitation bool `json:"isInvitation,omitempty"`
	// OwnResponse is the owner's own answer, when the owner is an attendee.
	OwnResponse *Response `json:"ownResponse,omitempty"`
	// ReplySentByServer: the owner's last answer was to go without a response, and the server
	// sent the organiser one anyway, having scheduled the copy by the time the answer reached it.
	ReplySentByServer bool `json:"replySentByServer,omitempty"`
}

// EditScope is what an edit changes: the event (a single event, or the whole series), or one
// occurrence.
type EditScope struct {
	Occurrence *EventTime `json:"occurrence,omitempty"`
}

// EditKind is what an edit does.
type EditKind string

// The edits.
const (
	EditCreate EditKind = "create"
	EditUpdate EditKind = "update"
	EditDelete EditKind = "delete"
	// EditRespond is the owner's answer to an invitation; SendReply false keeps the answer from
	// the organiser, and Comment is the owner's note to the organiser, sent with the reply.
	EditRespond EditKind = "respond"
	// EditOwnReminder is the owner's own reminder on an invitation, in minutes before the start;
	// nil for none.
	EditOwnReminder EditKind = "ownReminder"
	// EditGuestAnswer is a guest's answer to the owner's meeting, from their REPLY by mail (RFC
	// 6047), written to a CalDAV server that does not take REPLYs itself.
	EditGuestAnswer EditKind = "guestAnswer"
	// EditOrganiserChange is the organiser's update or cancellation of an invitation, from mail
	// (RFC 6047), written to the owner's copy on the server (RFC 6638 › 3.2.2.2). It changes
	// nothing itself: the object it is written onto is the organiser's change already.
	EditOrganiserChange EditKind = "organiserChange"
	// EditForward is the owner's forward of an invitation to the people in To, with Comment as
	// the note, sent through the calendar service (Graph's forward); it changes nothing held.
	EditForward EditKind = "forward"
)

// EventEdit is one change the owner makes to an event. The fields each kind uses: create
// Details and Rule; update Details, Rule and Scope; delete Scope; respond Response, Scope,
// SendReply and Comment; ownReminder Reminder and Scope; guestAnswer Email, Response and Scope;
// forward To, Comment and Scope.
type EventEdit struct {
	Kind      EditKind        `json:"kind"`
	Details   *EventDetails   `json:"details,omitempty"`
	Rule      *RecurrenceRule `json:"rule,omitempty"`
	Scope     EditScope       `json:"scope,omitzero"`
	Response  Response        `json:"response,omitempty"`
	SendReply bool            `json:"sendReply,omitempty"`
	Comment   string          `json:"comment,omitempty"`
	Reminder  *int            `json:"reminder,omitempty"`
	Email     string          `json:"email,omitempty"`
	// Proposal is, on a respond, the new time the owner proposes with the answer (a COUNTER by
	// mail, Graph's proposedNewTime).
	Proposal *EventProposal `json:"proposal,omitempty"`
	// Joins is, on a guestAnswer, that the guest is not on the meeting yet: someone it was
	// forwarded to, whose answer adds them (RFC 5546 › 3.2.3).
	Joins bool `json:"joins,omitempty"`
	// To is, on a forward, who the invitation goes to.
	To []string `json:"to,omitempty"`
}

// MaxComment is the longest comment kept on an answer, in characters.
const MaxComment = 2_000

// EditComment is a comment as an answer carries it: on one line (CR and LF become spaces, NUL
// goes), trimmed, at most MaxComment characters; empty when nothing is left.
func EditComment(text string) string {
	var b strings.Builder
	for _, r := range text {
		switch r {
		case 0:
		case '\r', '\n':
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	line := strings.TrimFunc(b.String(), func(r rune) bool { return r == '\t' || unicode.Is(unicode.Zs, r) })
	if runes := []rune(line); len(runes) > MaxComment {
		line = string(runes[:MaxComment])
	}
	return line
}

// InvitationMethod is an iTIP method an invitation in mail is read for: the same four values as
// the iCalendar adapter's, which the model does not import; the sync maps one to the other.
type InvitationMethod string

// The methods.
const (
	MethodRequest InvitationMethod = "REQUEST"
	MethodAdd     InvitationMethod = "ADD"
	MethodCancel  InvitationMethod = "CANCEL"
	MethodReply   InvitationMethod = "REPLY"
	// MethodCounter is a guest's proposal of a new time (RFC 5546 › 3.2.7).
	MethodCounter InvitationMethod = "COUNTER"
	// MethodDeclineCounter is the organiser's refusal of a proposal (RFC 5546 › 3.2.8).
	MethodDeclineCounter InvitationMethod = "DECLINECOUNTER"
)

// InvitationReply is who answered a REPLY, and how.
type InvitationReply struct {
	Email    string   `json:"email"`
	Response Response `json:"response"`
}

// InvitationState is what the store knows of the invitation a message carries.
type InvitationState struct {
	Method InvitationMethod `json:"method"`
	// Event is the event it is about, when the calendar holds it.
	Event *CalendarEvent `json:"event,omitempty"`
	// Sequence is the message's SEQUENCE.
	Sequence int `json:"sequence"`
	// IsOutdated: a newer SEQUENCE for the same event is already applied.
	IsOutdated bool `json:"isOutdated,omitempty"`
	// WasApplied false: the sender check failed, or there was nothing to apply.
	WasApplied bool `json:"wasApplied,omitempty"`
	// Reply is, for a REPLY, who answered and how.
	Reply *InvitationReply `json:"reply,omitempty"`
	// ForwardedBy is, for a REQUEST one of the meeting's guests passed on (RFC 5546 › 3.2.2.6),
	// that guest's address.
	ForwardedBy string `json:"forwardedBy,omitempty"`
	// RecurrenceID is the occurrence the message is about, as the message names it; nil for the
	// whole event.
	RecurrenceID *EventTime `json:"recurrenceID,omitempty"`
	// IsUpdate: a later version of a meeting the calendar already held (the phone or the server
	// applied it).
	IsUpdate bool `json:"isUpdate,omitempty"`
	// TimeMoved is, for an update the engine applied, whether its time moved; nil when unknown
	// or not an update.
	TimeMoved *bool `json:"timeMoved,omitempty"`
	// Title is the meeting's title as the message gave it, for when the calendar no longer holds
	// the event.
	Title string `json:"title,omitempty"`
	// WaitsForCalendar: an invitation (a REQUEST or ADD) whose meeting the calendar does not hold
	// yet, taken again after the account's calendar syncs: the server's own copy has not come down
	// yet (Exchange), or there was no calendar to put it in.
	WaitsForCalendar bool `json:"waitsForCalendar,omitempty"`
}
