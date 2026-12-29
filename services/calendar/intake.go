// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// The intake of invitations from mail: a fetched message with a calendar part is read as iTIP
// (RFC 5546) and applied to the store. An invitation goes in the calendar at once, an update or
// a cancellation changes the event it is about. Everything in the message came from its sender:
// only its ORGANIZER may change the calendar, never from Junk, and only for an invitation that
// names the account as an attendee.

// maxRetaken is the most held invitations one retake hands to the intake.
const maxRetaken = 100

// TakeInvitations hands the messages' bodies to the intake, oldest first (by date, then UID)
// whatever order they came in, so an update or a cancellation follows what it changes. A message
// without a body or a calendar part is left alone. One whose intake fails records nothing and is
// taken again by RetakeInvitations; the others go on, and the first failure is returned.
// Behind: the server's calendars are ahead of what is held for one of them, so they are to be
// synced: a guest's answer to the owner's own meeting that the server took itself (one that
// schedules, or Exchange), or an invitation waiting for Exchange's copy.
func (s *Syncer) TakeInvitations(ctx context.Context, ids []model.MessageID) (behind bool, err error) {
	err = s.exclusive(ctx, func(ctx context.Context) error {
		var err error
		behind, err = s.takeInvitations(ctx, ids)
		return err
	})
	return behind, err
}

// RetakeInvitations hands the account's held invitations not yet taken (an intake that failed,
// one moved out of Junk, or one waiting for the account's calendars) to the intake again, at most
// limit: after a calendar sync, or after a move. Without waitingForCalendars, only those with no
// record (one moved out of Junk).
func (s *Syncer) RetakeInvitations(ctx context.Context, limit int, waitingForCalendars bool) error {
	return s.exclusive(ctx, func(ctx context.Context) error {
		if limit <= 0 || limit > maxRetaken {
			limit = maxRetaken
		}
		ids, err := s.store.InvitationsAwaitingIntake(ctx, s.account.ID, limit, waitingForCalendars)
		if err != nil {
			return storeErr(err)
		}
		// Taken after a calendar sync: what the server was ahead with is in what it brought.
		_, err = s.takeInvitations(ctx, ids)
		return err
	})
}

// fetchedBody is a message's body with what the intake needs alongside it.
type fetchedBody struct {
	row    model.MessageRow
	data   []byte
	folder model.Folder
}

func (s *Syncer) takeInvitations(ctx context.Context, ids []model.MessageID) (bool, error) {
	var bodies []fetchedBody
	for _, id := range ids {
		row, err := s.store.Message(ctx, id)
		if errors.Is(err, store.ErrNoSuchMessage) {
			continue
		}
		if err != nil {
			return false, storeErr(err)
		}
		if row.Account != s.account.ID || !row.HasBody {
			continue
		}
		data, err := s.store.Body(ctx, id)
		if err != nil {
			return false, storeErr(err)
		}
		folder, err := s.store.Folder(ctx, row.Folder)
		if err != nil {
			return false, storeErr(err)
		}
		bodies = append(bodies, fetchedBody{row: row, data: data, folder: folder})
	}
	slices.SortStableFunc(bodies, func(a, b fetchedBody) int {
		if c := a.row.Date.Compare(b.row.Date); c != 0 {
			return c
		}
		return int(a.row.UID) - int(b.row.UID)
	})
	var first error
	answered := false
	for _, b := range bodies {
		took, err := s.takeInvitation(ctx, b)
		answered = answered || took
		if err != nil {
			if stopsTheRound(err) {
				return answered, err
			}
			if first == nil {
				first = err
			}
		}
	}
	return answered, first
}

// takeInvitation hands a body with a calendar part to the intake, with the account as stored now
// (its calendar may have been turned off since this syncer was made). A message marked as an
// invitation whose body does not read is kept as unreadable, so it is not read again. True for a
// guest's answer the server took itself (TakeInvitations).
func (s *Syncer) takeInvitation(ctx context.Context, b fetchedBody) (bool, error) {
	parsed, err := mime.Parse(b.data, mime.DefaultLimits())
	if err != nil {
		if b.row.IsInvitation {
			return false, storeErr(s.store.RecordUnreadableInvitation(ctx, b.row.ID))
		}
		return false, nil
	}
	if parsed.Calendar == nil {
		return false, nil
	}
	account, err := s.store.Account(ctx, s.account.ID)
	if err != nil {
		account = s.account
	}
	in := intake{s: s, row: b.row, account: account, window: s.span(), zone: s.zone()}
	_, err = in.process(ctx, parsed, b.folder)
	return in.calendarsBehind, err
}

// intake is one message's intake.
type intake struct {
	s       *Syncer
	row     model.MessageRow
	account model.Account
	window  store.Window
	zone    *time.Location
	method  model.InvitationMethod
	// calendarsBehind: the message says the server's calendars are ahead of what is held (a
	// guest's answer the server took, an invitation waiting for Exchange's copy).
	calendarsBehind bool
	// forwardedBy is, for a REQUEST one of the meeting's guests passed on, that guest's address.
	forwardedBy string
}

// process runs once per message (IsInvitationRecorded); true when the calendar was written (an
// event queued, or a held one changed). A message without a readable iTIP part is left alone; any
// other is recorded with what it did. A store failure records nothing, so a later pass takes the
// message again.
func (in *intake) process(ctx context.Context, parsed mime.Message, folder model.Folder) (bool, error) {
	st := in.s.store
	recorded, err := st.IsInvitationRecorded(ctx, in.row.ID)
	if err != nil || recorded {
		return false, storeErr(err)
	}
	read, ok := ical.ReadITIP(parsed.Calendar.Data, parsed.Calendar.Method)
	if !ok {
		// Unreadable, or not one of the four methods: kept as such, never read again.
		if parsed.Invitation {
			return false, storeErr(st.RecordUnreadableInvitation(ctx, in.row.ID))
		}
		return false, nil
	}
	in.method = model.InvitationMethod(read.Method)
	trusted := folder.Kind != model.FolderJunk && ical.SenderMayApply(read, in.row.From.Email)
	if !trusted && folder.Kind != model.FolderJunk && ical.IsForward(read, in.row.From.Email) {
		read, trusted = in.forwarded(read)
	}
	switch read.Method {
	case ical.MethodCounter, ical.MethodDeclineCounter:
		// About a meeting the calendars hold: before they are listed (the first sync) the message
		// waits for them, and is taken again after a calendar sync.
		if waiting, err := in.calendarsUnlisted(ctx); err != nil || (waiting && trusted) {
			if err != nil {
				return false, err
			}
			return false, in.record(ctx, read, 0, false, recordFacts{awaitingCalendar: true})
		}
	}
	switch read.Method {
	case ical.MethodCounter:
		// Recorded with who proposes, as a REPLY names who answered.
		if err := in.recordReply(ctx, read, trusted); err != nil || !trusted {
			return false, err
		}
		return false, in.takeCounter(ctx, read)
	case ical.MethodDeclineCounter:
		// Recorded with the organiser as who declined, when it came from them.
		var who *model.InvitationReply
		if trusted {
			who = &model.InvitationReply{Email: strings.ToLower(in.row.From.Email), Response: model.ResponseDeclined}
		}
		if err := in.record(ctx, read, 0, false, recordFacts{reply: who}); err != nil || !trusted {
			return false, err
		}
		return false, in.takeDeclineCounter(ctx, read)
	}
	if read.Method == ical.MethodReply {
		if err := in.recordReply(ctx, read, trusted); err != nil || !trusted {
			return false, err
		}
		in.calendarsBehind, err = in.takeGuestAnswer(ctx, read)
		return false, err
	}
	lead, hasLead := leadOfUID(read.Calendar, read.UID)
	if !trusted || in.account.CalDAVOff || !hasLead || !model.IsInvitation(lead, in.account.OwnEmails()) {
		in.s.log.Info("invitation refused", "why", refusal(trusted, folder, in.account, hasLead))
		return false, in.record(ctx, read, 0, false, recordFacts{})
	}
	if in.account.CalendarVia == model.CalendarViaGraph {
		return false, in.heldByExchange(ctx, read)
	}
	// Mail can come in before the calendars are listed (the first sync, a CalDAV address still to
	// be found): the message waits for them and is taken again after a calendar sync.
	listed, err := st.Calendars(ctx, in.account.ID)
	if err != nil {
		return false, storeErr(err)
	}
	if in.account.CalDAV == "" || len(listed) == 0 {
		return false, in.record(ctx, read, 0, false, recordFacts{awaitingCalendar: true})
	}
	held, ok, err := st.InvitationEvent(ctx, in.account.ID, read.UID)
	if err != nil {
		return false, storeErr(err)
	}
	if ok && in.forwardedBy != "" {
		// Only the organiser changes a meeting the calendar holds: a forward of it is the guest's copy.
		return false, in.record(ctx, read, 0, false, recordFacts{})
	}
	if !ok {
		if read.Method == ical.MethodCancel {
			return false, in.record(ctx, read, 0, false, recordFacts{})
		}
		return in.insert(ctx, read)
	}
	return in.change(ctx, held, read)
}

// forwarded is a guest's forward of an invitation (RFC 5546 › 3.2.2.6) as the account takes it:
// the account's address (the one the meeting lists, else the one the message came to) on every
// VEVENT as a guest, so each occurrence's answer goes to the organiser as any guest's does. The
// organiser's copy need not list that address, so a server that schedules is not trusted with the
// answer: the copy is the client's to answer from (RFC 6638 › 7.1), and the engine mails it. False
// for a meeting the account organises, and for the account's own mail (its forward, read back).
func (in *intake) forwarded(m ical.ITIPMessage) (ical.ITIPMessage, bool) {
	own := in.account.OwnEmails()
	lead, ok := leadOfUID(m.Calendar, m.UID)
	from := strings.ToLower(address(in.row.From.Email))
	if !ok || model.IsOrganizer(lead, own) || slices.Contains(own, from) {
		return m, false
	}
	in.forwardedBy = from
	guest := in.invitedAddress()
	if me, listed := model.OwnAttendee(lead, own); listed {
		guest = me.Email
	}
	invited := ical.Inviting(m, guest)
	invited.Calendar = ical.SettingScheduleAgentClient(invited.Calendar)
	return invited, true
}

// invitedAddress is the account's address the message came to, else the account's own.
func (in *intake) invitedAddress() string {
	for _, a := range slices.Concat(in.row.To, in.row.Cc) {
		if slices.ContainsFunc(in.account.OwnEmails(), func(own string) bool { return strings.EqualFold(own, a.Email) }) {
			return a.Email
		}
	}
	return in.account.Email
}

// calendarsUnlisted is whether the account keeps calendars whose list is not in the store yet.
func (in *intake) calendarsUnlisted(ctx context.Context) (bool, error) {
	if in.account.CalDAVOff {
		return false, nil
	}
	listed, err := in.s.store.Calendars(ctx, in.account.ID)
	if err != nil {
		return false, storeErr(err)
	}
	return len(listed) == 0, nil
}

// refusal is why an invitation was not taken, for the log: nothing from the message itself.
func refusal(trusted bool, folder model.Folder, account model.Account, hasEvent bool) string {
	switch {
	case folder.Kind == model.FolderJunk:
		return "in Junk"
	case !trusted:
		return "the sender is not its organiser"
	case account.CalDAVOff:
		return "calendars are off"
	case !hasEvent:
		return "it holds no event with its UID"
	}
	return "the account is not one of its attendees"
}

// leadOf is the series event's details, else the first override's.
func leadOf(s model.EventSeries) (model.EventDetails, bool) {
	if s.Base != nil {
		return *s.Base, true
	}
	if len(s.Overrides) > 0 {
		return s.Overrides[0].Details, true
	}
	return model.EventDetails{}, false
}

// seriesOfUID is the calendar's series of uid.
func seriesOfUID(c ical.Component, uid string) (model.EventSeries, bool) {
	for _, s := range Series(c) {
		if s.UID == uid {
			return s, true
		}
	}
	return model.EventSeries{}, false
}

func leadOfUID(c ical.Component, uid string) (model.EventDetails, bool) {
	s, ok := seriesOfUID(c, uid)
	if !ok {
		return model.EventDetails{}, false
	}
	return leadOf(s)
}

// recordFacts are what a record says beyond the message.
type recordFacts struct {
	reply            *model.InvitationReply
	awaitingCalendar bool
	isUpdate         bool
	timeMoved        *bool
}

func (in *intake) record(ctx context.Context, m ical.ITIPMessage, event model.EventID, applied bool, f recordFacts) error {
	zones := Zones(m.Calendar)
	lead, _ := leadOfUID(m.Calendar, m.UID)
	var recurrence *model.EventTime
	if m.RecurrenceID != nil {
		if t, ok := TimeOf(*m.RecurrenceID, zones); ok {
			recurrence = &t
		}
	}
	return storeErr(in.s.store.RecordInvitation(ctx, store.InvitationRecord{Message: in.row.ID, Method: in.method, UID: m.UID,
		RecurrenceID: recurrence, Sequence: m.Sequence, Event: event, Applied: applied, Reply: f.reply,
		AwaitingCalendar: f.awaitingCalendar, IsUpdate: f.isUpdate, TimeMoved: f.timeMoved, Title: lead.Title, ForwardedBy: in.forwardedBy}))
}

// recordReply records a REPLY; it names who answered only when it came from that attendee.
func (in *intake) recordReply(ctx context.Context, m ical.ITIPMessage, trusted bool) error {
	var answer *model.InvitationReply
	if trusted {
		sender := strings.ToLower(in.row.From.Email)
		if lead, ok := leadOfUID(m.Calendar, m.UID); ok {
			for _, a := range lead.Attendees {
				if strings.ToLower(a.Email) == sender {
					answer = &model.InvitationReply{Email: sender, Response: a.Response}
					break
				}
			}
		}
	}
	return in.record(ctx, m, 0, false, recordFacts{reply: answer})
}

// takeGuestAnswer writes a guest's REPLY to the owner's own meeting, for the series and each
// occurrence it answers, where the CalDAV server does not take REPLYs itself (one that schedules
// updates the organiser's copy, RFC 6638 › 3.2.2.3). Graph's server takes them for a Graph
// calendar. True where the server took it: the organiser's copy there has changed.
func (in *intake) takeGuestAnswer(ctx context.Context, m ical.ITIPMessage) (bool, error) {
	a, st := in.account, in.s.store
	if a.CalDAVOff || !slices.Contains(a.OwnEmails(), m.Organizer) {
		return false, nil
	}
	switch a.CalendarVia {
	case model.CalendarViaGraph:
	case model.CalendarViaCalDAV:
		if a.CalDAV == "" {
			return false, nil
		}
	default:
		return false, nil
	}
	// Only an answer about a meeting the account holds: anyone may write a REPLY.
	event, ok, err := st.InvitationEvent(ctx, a.ID, m.UID)
	if err != nil || !ok {
		return false, storeErr(err)
	}
	if a.CalendarVia == model.CalendarViaGraph {
		return true, nil
	}
	schedules, err := st.ServerSchedules(ctx, a.ID)
	if err != nil || schedules {
		return schedules && err == nil, storeErr(err)
	}
	data, err := st.EventObject(ctx, event)
	if err != nil {
		return false, storeErr(err)
	}
	held, err := ical.Read(data)
	if data == nil || err != nil {
		return false, nil
	}
	// Its RECURRENCE-IDs written as the meeting writes the same occurrences, so they match.
	series, ok := seriesOfUID(aligned(m, held, in.zone).Calendar, m.UID)
	if !ok {
		return false, nil
	}
	stamp, _ := ical.Stamp(m)
	guest := strings.ToLower(in.row.From.Email)
	type answer struct {
		scope   model.EditScope
		details model.EventDetails
	}
	var answers []answer
	if series.Base != nil {
		answers = append(answers, answer{details: *series.Base})
	}
	for _, o := range series.Overrides {
		at := o.RecurrenceID
		answers = append(answers, answer{scope: model.EditScope{Occurrence: &at}, details: o.Details})
	}
	for _, ans := range answers {
		for _, own := range ans.details.Attendees {
			if strings.ToLower(own.Email) != guest {
				continue
			}
			if own.Response != model.ResponseNeedsAction && own.Response != model.ResponseDelegated {
				// Someone the meeting was forwarded to answers it: the store adds them to the
				// meeting (RFC 5546 › 3.2.3), only for this one guest, the REPLY's one ATTENDEE.
				if _, err := st.TakeGuestAnswer(ctx, event, store.GuestAnswer{Guest: guest, Response: own.Response,
					Scope: ans.scope, Sequence: ans.details.Sequence, Stamp: stamp, Add: true}); err != nil {
					return false, storeErr(err)
				}
			}
			break
		}
	}
	return false, nil
}

// heldByExchange is a Graph calendar's invitation: Exchange puts it in the calendar and changes
// it there, and answers go through Graph, so the mail writes nothing. It shows the meeting
// Exchange holds (as applied). Before Exchange's copy has come down it waits for one calendar
// sync; one Exchange still does not hold then (declined or deleted elsewhere, out of the window)
// it never will, and is only recorded, as a cancellation of a meeting not held is.
func (in *intake) heldByExchange(ctx context.Context, m ical.ITIPMessage) error {
	st := in.s.store
	held, ok, err := st.InvitationEvent(ctx, in.account.ID, m.UID)
	if err != nil {
		return storeErr(err)
	}
	if ok {
		return in.record(ctx, m, held, true, recordFacts{})
	}
	waitedBefore, err := st.HasInvitationRecord(ctx, in.row.ID)
	if err != nil {
		return storeErr(err)
	}
	// Waiting for Exchange's copy: the calendars are synced for it now, not at their next turn.
	awaiting := m.Method != ical.MethodCancel && !waitedBefore
	in.calendarsBehind = awaiting
	return in.record(ctx, m, 0, false, recordFacts{awaitingCalendar: awaiting})
}

// insert puts a new invitation in the account's calendar for invitations: the default calendar
// when it is this account's, else its first writable one. With none it waits, and is taken again
// after the next calendar sync.
func (in *intake) insert(ctx context.Context, m ical.ITIPMessage) (bool, error) {
	st := in.s.store
	calendar := ical.Applying(m, nil, in.account.OwnEmails())
	target, hasTarget, err := in.invitationCalendar(ctx)
	if err != nil {
		return false, err
	}
	series, hasSeries := seriesOfUID(calendar, m.UID)
	if !hasTarget || !hasSeries {
		return false, in.record(ctx, m, 0, false, recordFacts{awaitingCalendar: true})
	}
	calledOff, err := st.IsCalledOff(ctx, in.account.ID, m.UID, m.Sequence)
	if err != nil {
		return false, storeErr(err)
	}
	if calledOff {
		in.s.log.Info("invitation refused", "why", "the meeting was called off")
		return false, in.record(ctx, m, 0, false, recordFacts{})
	}
	id, err := st.InsertInvitation(ctx, store.InvitationCopy{ICS: ical.Write(calendar), Series: series, UID: m.UID,
		Calendar: target}, in.window)
	switch {
	case errors.Is(err, store.ErrNoCalDAV) || errors.Is(err, store.ErrNoSuchCalendar):
		return false, in.record(ctx, m, 0, false, recordFacts{awaitingCalendar: true})
	case errors.Is(err, store.ErrReadOnly):
		return false, in.record(ctx, m, 0, false, recordFacts{})
	case err != nil:
		return false, storeErr(err)
	}
	return true, in.record(ctx, m, id, true, recordFacts{})
}

// change applies an update or a cancellation to the event held for the UID, when the copy is of
// that UID, the message's organiser is the one the calendar holds, and the message is not older
// than the copy. A message as old as the copy is already in it: applied. True when the event was
// changed.
func (in *intake) change(ctx context.Context, id model.EventID, read ical.ITIPMessage) (bool, error) {
	st := in.s.store
	data, err := st.EventObject(ctx, id)
	if err != nil {
		return false, storeErr(err)
	}
	held, err := ical.Read(data)
	if data == nil || err != nil || !onlyUID(held, read.UID) {
		return false, in.record(ctx, read, 0, false, recordFacts{})
	}
	shown, hasShown, err := st.Series(ctx, id)
	if err != nil {
		return false, storeErr(err)
	}
	// Only the meeting's own organiser changes it: a co-attendee who knows the UID and names
	// herself ORGANIZER (and is the From) is not the organiser the calendar holds.
	heldOrganizer := ""
	if lead, ok := leadOf(shown); hasShown && ok {
		heldOrganizer = lead.Organizer
	} else if lead, ok := leadOfUID(held, read.UID); ok {
		heldOrganizer = lead.Organizer
	}
	if heldOrganizer == "" || read.Organizer == "" ||
		strings.ToLower(strings.TrimSpace(heldOrganizer)) != strings.ToLower(read.Organizer) {
		return false, in.record(ctx, read, 0, false, recordFacts{})
	}
	message := aligned(read, held, in.zone)
	// The engine may hold a later change than the server's copy says (the organiser's updates to a
	// server copy are shown here only until the server sends its own).
	older := hasShown && message.Sequence < sequenceShown(shown, message, in.zone)
	apply := !older && (message.Method == ical.MethodCancel || ical.IsNewer(message, held))
	isRequest := message.Method == ical.MethodRequest || message.Method == ical.MethodAdd
	var timeMoved *bool
	if apply {
		if isRequest {
			moved := movesTime(message, held)
			timeMoved = &moved
		}
		result := withoutGoneOverrides(ical.Applying(message, &held, in.account.OwnEmails()), message, in.zone)
		series, ok := seriesOfUID(result, message.UID)
		if !ok {
			return false, in.record(ctx, message, id, false, recordFacts{})
		}
		err := st.ApplyInvitationChange(ctx, id, ical.Write(result), series, in.window)
		switch {
		case errors.Is(err, store.ErrReadOnly) || errors.Is(err, store.ErrNoSuchEvent):
			return false, in.record(ctx, message, 0, false, recordFacts{})
		case err != nil:
			return false, storeErr(err)
		}
	}
	// An update the engine applied; one the server applied first is told by the store from the
	// earlier messages of this account (Invitation).
	return apply, in.record(ctx, message, id, true, recordFacts{isUpdate: timeMoved != nil, timeMoved: timeMoved})
}

// withoutGoneOverrides is the copy after a REQUEST of the series without the overrides of
// occurrences the series no longer has. A RECURRENCE-ID names an instance of the recurrence set
// (RFC 5545 § 3.8.4.4), and the organiser's REQUEST of the series is that set as it now is (RFC
// 5546 § 3.2.2): an override of an instance outside it stands for nothing. An override the
// message carries stays, as does one whose time does not read, and one the series' layout could
// not reach within its budget. The series is laid out once, over the span of the overrides.
func withoutGoneOverrides(c ical.Component, m ical.ITIPMessage, zone *time.Location) ical.Component {
	if m.Method != ical.MethodRequest || m.RecurrenceID != nil {
		return c
	}
	series, ok := seriesOfUID(c, m.UID)
	if !ok || series.Base == nil {
		return c
	}
	series.Overrides = nil
	theirs := Zones(m.Calendar)
	var carried []time.Time
	for _, e := range m.Calendar.Components {
		if line, ok := e.First("RECURRENCE-ID"); e.Name == "VEVENT" && ok {
			if at, ok := instantOf(line, theirs, zone); ok {
				carried = append(carried, at)
			}
		}
	}
	ours := Zones(c)
	// The instant each override of the UID names, by its place in c; those not carried are asked
	// about together.
	held := map[int]time.Time{}
	var asked []time.Time
	for i, e := range c.Components {
		uid, _ := e.First("UID")
		line, ok := e.First("RECURRENCE-ID")
		if e.Name != "VEVENT" || !ok || strings.TrimSpace(uid.Value) != m.UID {
			continue
		}
		if at, ok := instantOf(line, ours, zone); ok && !slices.ContainsFunc(carried, at.Equal) {
			held[i] = at
			asked = append(asked, at)
		}
	}
	if len(asked) == 0 {
		return c
	}
	is, known := model.InstancesAt(series, asked, zone)
	gone := map[int64]bool{}
	for i, at := range asked {
		if known[i] && !is[i] {
			gone[at.Unix()] = true
		}
	}
	result := c
	result.Components = nil
	for i, e := range c.Components {
		if at, ok := held[i]; !ok || !gone[at.Unix()] {
			result.Components = append(result.Components, e)
		}
	}
	return result
}

// onlyUID is whether the copy has VEVENTs, every one of uid.
func onlyUID(c ical.Component, uid string) bool {
	found := false
	for _, e := range c.Components {
		if e.Name != "VEVENT" {
			continue
		}
		p, _ := e.First("UID")
		if strings.TrimSpace(p.Value) != uid {
			return false
		}
		found = true
	}
	return found
}

// sequenceShown is the SEQUENCE shown for the message's occurrence (its override's), else for the
// series.
func sequenceShown(series model.EventSeries, m ical.ITIPMessage, zone *time.Location) int {
	if m.RecurrenceID != nil {
		if moment, ok := instantOf(*m.RecurrenceID, Zones(m.Calendar), zone); ok {
			for _, o := range series.Overrides {
				if at, ok := o.RecurrenceID.Instant(zone, series.Zones); ok && at.Equal(moment) {
					return o.Details.Sequence
				}
			}
		}
	}
	lead, _ := leadOf(series)
	return lead.Sequence
}

func (in *intake) invitationCalendar(ctx context.Context) (model.CalendarID, bool, error) {
	st := in.s.store
	chosen, ok, err := st.DefaultCalendar(ctx)
	if err != nil {
		return 0, false, storeErr(err)
	}
	if ok && chosen.AccountID == in.account.ID && !chosen.IsReadOnly {
		return chosen.ID, true, nil
	}
	all, err := st.Calendars(ctx, in.account.ID)
	if err != nil {
		return 0, false, storeErr(err)
	}
	for _, c := range all {
		if !c.IsReadOnly {
			return c.ID, true, nil
		}
	}
	return 0, false, nil
}

func instantOf(line ical.Property, zones map[string]model.ZoneRules, zone *time.Location) (time.Time, bool) {
	t, ok := TimeOf(line, zones)
	if !ok {
		return time.Time{}, false
	}
	return t.Instant(zone, zones)
}

// aligned is the message with its RECURRENCE-IDs written as the stored copy writes the same
// occurrence: a TZID form and a UTC form of one instant are one occurrence, and iTIP matches them
// by text.
func aligned(m ical.ITIPMessage, stored ical.Component, zone *time.Location) ical.ITIPMessage {
	ours := Zones(stored)
	type heldLine struct {
		at   time.Time
		line ical.Property
	}
	var held []heldLine
	for _, c := range stored.Components {
		if c.Name != "VEVENT" {
			continue
		}
		line, ok := c.First("RECURRENCE-ID")
		if !ok {
			continue
		}
		if at, ok := instantOf(line, ours, zone); ok {
			held = append(held, heldLine{at, line})
		}
	}
	if len(held) == 0 {
		return m
	}
	theirs := Zones(m.Calendar)
	matching := func(line ical.Property) (ical.Property, bool) {
		at, ok := instantOf(line, theirs, zone)
		if !ok {
			return ical.Property{}, false
		}
		for _, h := range held {
			if !h.at.Equal(at) {
				continue
			}
			if h.line.Equal(line) {
				return ical.Property{}, false
			}
			// The occurrence as stored, with the message's own RANGE.
			var params []ical.Parameter
			for _, p := range h.line.Params {
				if p.Name != "RANGE" {
					params = append(params, p)
				}
			}
			for _, p := range line.Params {
				if p.Name == "RANGE" {
					params = append(params, p)
				}
			}
			return ical.NewProperty(h.line.Name, h.line.Value, params...), true
		}
		return ical.Property{}, false
	}
	result := m
	result.Calendar.Components = make([]ical.Component, len(m.Calendar.Components))
	for i, c := range m.Calendar.Components {
		result.Calendar.Components[i] = c
		if c.Name != "VEVENT" {
			continue
		}
		if line, ok := c.First("RECURRENCE-ID"); ok {
			if stored, ok := matching(line); ok {
				result.Calendar.Components[i] = c.Replacing("RECURRENCE-ID", stored)
			}
		}
	}
	if m.RecurrenceID != nil {
		if stored, ok := matching(*m.RecurrenceID); ok {
			result.RecurrenceID = &stored
		}
	}
	return result
}

// moment is an instant that may be unknown; two unknown ones are equal.
type moment struct {
	at    int64
	known bool
}

func momentOf(t model.EventTime, zones map[string]model.ZoneRules) moment {
	at, ok := t.Instant(time.UTC, zones)
	if !ok {
		return moment{}
	}
	return moment{at.Unix(), true}
}

// movesTime is whether m, applied to held, moves the meeting, compared by instant: the series
// event's start, end or repeat changed, an occurrence the copy holds changed its start or end, or
// an occurrence new to the copy starts elsewhere than the occurrence it stands for or lasts
// another length than the series.
func movesTime(m ical.ITIPMessage, held ical.Component) bool {
	next, ok := seriesOfUID(m.Calendar, m.UID)
	if !ok {
		return false
	}
	old, hasOld := seriesOfUID(held, m.UID)
	span := func(d *model.EventDetails, zones map[string]model.ZoneRules) [2]moment {
		if d == nil {
			return [2]moment{}
		}
		return [2]moment{momentOf(d.Start, zones), momentOf(d.End, zones)}
	}
	length := func(d *model.EventDetails, zones map[string]model.ZoneRules) (int64, bool) {
		if d == nil {
			return 0, false
		}
		s, e := momentOf(d.Start, zones), momentOf(d.End, zones)
		return e.at - s.at, s.known && e.known
	}
	moments := func(times []model.EventTime, zones map[string]model.ZoneRules) map[int64]bool {
		out := map[int64]bool{}
		for _, t := range times {
			if m := momentOf(t, zones); m.known {
				out[m.at] = true
			}
		}
		return out
	}
	sameSet := func(a, b map[int64]bool) bool {
		if len(a) != len(b) {
			return false
		}
		for k := range a {
			if !b[k] {
				return false
			}
		}
		return true
	}
	var oldZones map[string]model.ZoneRules
	var oldBase *model.EventDetails
	if hasOld {
		oldZones, oldBase = old.Zones, old.Base
	}
	if next.Base != nil {
		if oldBase == nil {
			return true
		}
		if span(next.Base, next.Zones) != span(oldBase, oldZones) || !sameRule(next.Rule, old.Rule) ||
			!sameSet(moments(next.RDates, next.Zones), moments(old.RDates, oldZones)) ||
			!sameSet(moments(next.ExDates, next.Zones), moments(old.ExDates, oldZones)) {
			return true
		}
	}
	for _, own := range next.Overrides {
		at := momentOf(own.RecurrenceID, next.Zones)
		var before *model.EventOverride
		if hasOld {
			for i := range old.Overrides {
				if momentOf(old.Overrides[i].RecurrenceID, oldZones) == at {
					before = &old.Overrides[i]
					break
				}
			}
		}
		if before != nil {
			if span(&own.Details, next.Zones) != span(&before.Details, oldZones) {
				return true
			}
			continue
		}
		if momentOf(own.Details.Start, next.Zones) != at {
			return true
		}
		seriesLength, known := length(oldBase, oldZones)
		if !known {
			seriesLength, known = length(next.Base, next.Zones)
		}
		if ownLength, ok := length(&own.Details, next.Zones); known && ok && ownLength != seriesLength {
			return true
		}
	}
	return false
}
