// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
)

// migrations are the schema's changes, applied once each, in order. A migration is never edited
// once released; a change is a new one at the end.
var migrations = []string{
	// 1: the gate's standing rules, per account and class.
	`CREATE TABLE gate_rules (
		account TEXT NOT NULL,
		class   TEXT NOT NULL,
		rule    TEXT NOT NULL,
		PRIMARY KEY (account, class)
	)`,
	// 2: mail. Times are Unix nanoseconds; a HIGHESTMODSEQ is its uint64 by bit pattern, NULL when
	// the next sync must reconcile in full. A row the server has not numbered yet (an unsaved
	// draft, a move not settled) has uid 0; every other uid is one row per folder. A message's
	// search entry goes with it (the trigger), however it goes.
	`CREATE TABLE account (
		id         TEXT PRIMARY KEY,
		email      TEXT NOT NULL,
		sort_order INTEGER NOT NULL,
		data       TEXT NOT NULL
	);
	CREATE TABLE folder (
		id             INTEGER PRIMARY KEY AUTOINCREMENT,
		account        TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		path           TEXT NOT NULL,
		name           TEXT NOT NULL,
		kind           TEXT NOT NULL,
		uid_validity   INTEGER NOT NULL,
		highest_modseq INTEGER,
		held_since     INTEGER,
		is_favorite    INTEGER NOT NULL,
		delimiter      TEXT NOT NULL,
		UNIQUE (account, path)
	);
	CREATE TABLE message (
		id                INTEGER PRIMARY KEY AUTOINCREMENT,
		account           TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		folder            INTEGER NOT NULL REFERENCES folder(id) ON DELETE CASCADE,
		uid               INTEGER NOT NULL,
		thread            TEXT NOT NULL,
		from_name         TEXT NOT NULL,
		from_email        TEXT NOT NULL,
		from_key          TEXT NOT NULL,
		to_json           TEXT NOT NULL,
		cc_json           TEXT NOT NULL,
		people_key        TEXT NOT NULL,
		subject           TEXT NOT NULL,
		preview           TEXT NOT NULL,
		date              INTEGER NOT NULL,
		is_read           INTEGER NOT NULL,
		is_flagged        INTEGER NOT NULL,
		has_attachment    INTEGER NOT NULL,
		is_invitation     INTEGER NOT NULL,
		inbox_class       TEXT NOT NULL,
		message_id_header TEXT,
		not_sent          TEXT,
		is_protected      INTEGER NOT NULL DEFAULT 0,
		is_decrypted      INTEGER NOT NULL DEFAULT 0,
		submitted_to      TEXT,
		body              BLOB
	);
	CREATE UNIQUE INDEX message_folder_uid ON message(folder, uid) WHERE uid > 0;
	CREATE INDEX message_folder_placeholder ON message(folder, message_id_header) WHERE uid = 0;
	CREATE INDEX message_header ON message(account, message_id_header);
	CREATE INDEX message_thread ON message(account, thread, date);
	CREATE INDEX message_folder_date ON message(folder, date);
	CREATE INDEX message_from ON message(from_key);
	CREATE TABLE message_ref (
		message INTEGER NOT NULL REFERENCES message(id) ON DELETE CASCADE,
		account TEXT NOT NULL,
		ref     TEXT NOT NULL,
		PRIMARY KEY (message, ref)
	);
	CREATE INDEX message_ref_ref ON message_ref(account, ref);
	CREATE TABLE sender_override (
		email TEXT PRIMARY KEY,
		class TEXT NOT NULL
	);
	CREATE TABLE pending_action (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		account       TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		action        TEXT NOT NULL,
		source_folder INTEGER,
		source_uid    INTEGER NOT NULL,
		attempts      INTEGER NOT NULL DEFAULT 0,
		code          TEXT NOT NULL DEFAULT '',
		set_aside     INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX pending_action_account ON pending_action(account, set_aside, id);
	CREATE VIRTUAL TABLE message_fts USING fts5(
		subject, sender_name, sender_address, preview, body,
		tokenize = 'unicode61 remove_diacritics 2'
	);
	CREATE VIRTUAL TABLE message_vocab USING fts5vocab(message_fts, row);
	CREATE TRIGGER message_unindexed AFTER DELETE ON message BEGIN
		DELETE FROM message_fts WHERE rowid = old.id;
	END`,
	// 3: calendars and contacts. A calendar or event of no account (NULL) is a subscribed one,
	// which stays when an account goes. An event keeps the calendar object as the server last gave
	// it (ics), beside the series shown (series_json) and the owner's edits not sent yet, in order
	// (pending_json); revision counts the owner's edits, so a send can tell it was overtaken;
	// new_href and new_ics are where a create was first sent, and with what; detailed and organizer
	// are the series' ownership; hidden: the owner declined all of it; reply_sent: the revision up
	// to which replies were queued as mail; applied_ics: the organiser's last change from mail while
	// the server's copy is older. Occurrences are laid out in the window and zone calendar_meta
	// holds, times in Unix seconds, each with its words in occurrence_fts. A contact keeps its card
	// as the server gave it (vcard) beside what is shown, its words in contact_fts and its phone
	// numbers' digits for search. Each entry of a search index goes with its row (the triggers).
	`CREATE TABLE calendar (
		id                 INTEGER PRIMARY KEY AUTOINCREMENT,
		account            TEXT REFERENCES account(id) ON DELETE CASCADE,
		href               TEXT NOT NULL,
		name               TEXT NOT NULL,
		color              INTEGER NOT NULL,
		is_read_only       INTEGER NOT NULL,
		is_default         INTEGER NOT NULL DEFAULT 0,
		sync_token         TEXT,
		window_listed_from INTEGER,
		gone               INTEGER NOT NULL DEFAULT 0,
		UNIQUE (account, href)
	);
	CREATE TABLE event (
		id                  INTEGER PRIMARY KEY AUTOINCREMENT,
		account             TEXT REFERENCES account(id) ON DELETE CASCADE,
		calendar            INTEGER NOT NULL REFERENCES calendar(id) ON DELETE CASCADE,
		href                TEXT,
		etag                TEXT,
		ics                 BLOB,
		uid                 TEXT NOT NULL,
		series_json         TEXT NOT NULL,
		pending_json        TEXT,
		conflict_json       TEXT,
		change_failed       INTEGER NOT NULL DEFAULT 0,
		attempts            INTEGER NOT NULL DEFAULT 0,
		revision            INTEGER NOT NULL DEFAULT 0,
		new_href            TEXT,
		new_ics             BLOB,
		detailed            INTEGER NOT NULL DEFAULT 0,
		organizer           TEXT,
		origin              TEXT NOT NULL DEFAULT 'server',
		hidden              INTEGER NOT NULL DEFAULT 0,
		reply_sent          INTEGER NOT NULL DEFAULT 0,
		schedule_tag        TEXT,
		applied_ics         BLOB,
		failed_reply_json   TEXT,
		server_replied_json TEXT
	);
	CREATE INDEX event_calendar_href ON event(calendar, href);
	CREATE INDEX event_uid ON event(account, uid);
	CREATE TABLE occurrence (
		id                 INTEGER PRIMARY KEY AUTOINCREMENT,
		event              INTEGER NOT NULL REFERENCES event(id) ON DELETE CASCADE,
		recurrence_id_json TEXT,
		details_json       TEXT NOT NULL,
		start_utc          INTEGER NOT NULL,
		end_utc            INTEGER NOT NULL,
		all_day_start      INTEGER,
		all_day_end        INTEGER
	);
	CREATE INDEX occurrence_start ON occurrence(start_utc);
	CREATE INDEX occurrence_all_day ON occurrence(all_day_start);
	CREATE INDEX occurrence_event ON occurrence(event);
	CREATE VIRTUAL TABLE occurrence_fts USING fts5(words, tokenize = 'unicode61 remove_diacritics 2');
	CREATE TRIGGER occurrence_unindexed AFTER DELETE ON occurrence BEGIN
		DELETE FROM occurrence_fts WHERE rowid = old.id;
	END;
	CREATE TABLE calendar_meta (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);
	CREATE TABLE event_skipped (
		calendar INTEGER NOT NULL REFERENCES calendar(id) ON DELETE CASCADE,
		href     TEXT NOT NULL,
		etag     TEXT NOT NULL,
		refused  INTEGER NOT NULL,
		PRIMARY KEY (calendar, href)
	);
	CREATE TABLE invitation_message (
		message            INTEGER PRIMARY KEY REFERENCES message(id) ON DELETE CASCADE,
		method             TEXT NOT NULL,
		uid                TEXT NOT NULL,
		recurrence_id_json TEXT,
		sequence           INTEGER NOT NULL,
		event              INTEGER REFERENCES event(id) ON DELETE SET NULL,
		applied            INTEGER NOT NULL,
		reply_email        TEXT,
		reply_response     TEXT,
		awaiting_calendar  INTEGER NOT NULL DEFAULT 0,
		is_update          INTEGER NOT NULL DEFAULT 0,
		time_moved         INTEGER,
		title              TEXT
	);
	CREATE INDEX invitation_message_uid ON invitation_message(uid);
	CREATE TABLE caldav_scheduling (
		account   TEXT PRIMARY KEY REFERENCES account(id) ON DELETE CASCADE,
		schedules INTEGER NOT NULL
	);
	CREATE TABLE meeting_mail_owed (
		id       INTEGER PRIMARY KEY AUTOINCREMENT,
		account  TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		row_json TEXT NOT NULL,
		body     BLOB NOT NULL,
		text     TEXT NOT NULL
	);
	CREATE TABLE guest_answer (
		event    INTEGER NOT NULL REFERENCES event(id) ON DELETE CASCADE,
		guest    TEXT NOT NULL,
		scope    TEXT NOT NULL,
		sequence INTEGER NOT NULL,
		stamp    INTEGER,
		PRIMARY KEY (event, guest, scope)
	);
	CREATE TABLE calendar_subscription (
		calendar      INTEGER PRIMARY KEY REFERENCES calendar(id) ON DELETE CASCADE,
		key           TEXT NOT NULL UNIQUE,
		host          TEXT NOT NULL,
		etag          TEXT,
		last_modified TEXT,
		body_hash     TEXT,
		fetched_at    INTEGER,
		failure       TEXT
	);
	CREATE TABLE address_book (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		account      TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		href         TEXT NOT NULL,
		name         TEXT NOT NULL,
		is_read_only INTEGER NOT NULL,
		sync_token   TEXT,
		gone         INTEGER NOT NULL DEFAULT 0,
		UNIQUE (account, href)
	);
	CREATE TABLE contact (
		id             INTEGER PRIMARY KEY AUTOINCREMENT,
		account        TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		address_book   INTEGER NOT NULL REFERENCES address_book(id) ON DELETE CASCADE,
		href           TEXT,
		etag           TEXT,
		vcard          BLOB,
		details_json   TEXT NOT NULL,
		sort_key       TEXT NOT NULL,
		photo          BLOB,
		conflict_json  TEXT,
		pending_change TEXT,
		change_failed  INTEGER NOT NULL DEFAULT 0,
		attempts       INTEGER NOT NULL DEFAULT 0,
		revision       INTEGER NOT NULL DEFAULT 0,
		new_href       TEXT,
		new_card       BLOB,
		photo_pending  INTEGER NOT NULL DEFAULT 0,
		photo_failed   INTEGER NOT NULL DEFAULT 0,
		phone_digits   TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX contact_book_href ON contact(address_book, href);
	CREATE INDEX contact_sort ON contact(sort_key, id);
	CREATE TABLE contact_email (
		contact INTEGER NOT NULL REFERENCES contact(id) ON DELETE CASCADE,
		account TEXT NOT NULL,
		email   TEXT NOT NULL
	);
	CREATE INDEX contact_email_lookup ON contact_email(account, email);
	CREATE INDEX contact_email_contact ON contact_email(contact);
	CREATE VIRTUAL TABLE contact_fts USING fts5(names, organization, emails, tokenize = 'unicode61 remove_diacritics 2');
	CREATE TRIGGER contact_unindexed AFTER DELETE ON contact BEGIN
		DELETE FROM contact_fts WHERE rowid = old.id;
	END`,
	// 4: what a draft was asked to be sent with (a model.ProtectionRequirement as JSON), NULL for
	// nothing.
	`ALTER TABLE message ADD COLUMN protection TEXT`,
	// 5: the daemon's settings, its own and each account's, as JSON values.
	`CREATE TABLE setting (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);
	CREATE TABLE account_setting (
		account TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		key     TEXT NOT NULL,
		value   TEXT NOT NULL,
		PRIMARY KEY (account, key)
	)`,
	// 6: the diagnostics journal: each sync and send by its code ("" when it worked), never text.
	// An entry outlives its account (a report names a removed one by its fingerprint). Times are
	// Unix nanoseconds; ids are never reused, so a cursor stays where it was.
	`CREATE TABLE diagnostics_journal (
		id        INTEGER PRIMARY KEY AUTOINCREMENT,
		time      INTEGER NOT NULL,
		account   TEXT NOT NULL,
		area      TEXT NOT NULL,
		code      TEXT NOT NULL,
		retryable INTEGER NOT NULL
	);
	CREATE INDEX diagnostics_journal_time ON diagnostics_journal(time)`,
	// 7: a failed change is never set aside any more, so the queue has no set_aside column.
	`DROP INDEX pending_action_account;
	ALTER TABLE pending_action DROP COLUMN set_aside;
	CREATE INDEX pending_action_account ON pending_action(account, id)`,
	// When a folder change was last tried (unix seconds), so its tries count once a minute.
	`ALTER TABLE pending_action ADD COLUMN tried_at INTEGER`,
	// How far each account's Inbox has been announced, per kind (the app's notices, the pushes'):
	// its UIDVALIDITY, the last UID passed, and when the mark was set (unix nanoseconds).
	`CREATE TABLE notice_mark (
		account      TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		kind         TEXT NOT NULL,
		uid_validity INTEGER NOT NULL,
		last_uid     INTEGER NOT NULL,
		marked_at    INTEGER NOT NULL,
		PRIMARY KEY (account, kind)
	)`,
	// The phone's push: each account's registration (its relay subscription, the method and its
	// handle, the account as it last was), an address issued and not yet checked, the accounts
	// whose address was dropped, the relay device (its id and the APNs token it was last given;
	// its secret is in the secret store) and when each subscription was last renewed (unix
	// nanoseconds, NULL before its first). No secret is in any of them.
	`CREATE TABLE push_registration (
		subscription TEXT PRIMARY KEY,
		account      TEXT NOT NULL,
		account_data TEXT NOT NULL,
		push_url     TEXT NOT NULL,
		method       TEXT NOT NULL,
		handle       TEXT NOT NULL,
		address      TEXT NOT NULL
	);
	CREATE INDEX push_registration_account ON push_registration(account);
	CREATE TABLE push_issued (
		account      TEXT PRIMARY KEY,
		account_data TEXT NOT NULL,
		subscription TEXT NOT NULL,
		push_url     TEXT NOT NULL,
		method       TEXT NOT NULL,
		handle       TEXT NOT NULL,
		address      TEXT NOT NULL
	);
	CREATE TABLE push_dropped (account TEXT PRIMARY KEY);
	CREATE TABLE push_device (
		only      INTEGER PRIMARY KEY CHECK (only = 1),
		device_id TEXT NOT NULL,
		token     BLOB NOT NULL
	);
	CREATE TABLE push_renewal (
		subscription TEXT PRIMARY KEY,
		renewed_at   INTEGER
	)`,
	// The folder change of each account its server refused, or that was given up, and undone
	// here, kept until the owner has seen it: the refused change's queue id, the folder's name and
	// whether it never reached the server. A newer refusal takes the older's place.
	`CREATE TABLE folder_refusal (
		account TEXT PRIMARY KEY REFERENCES account(id) ON DELETE CASCADE,
		change  INTEGER NOT NULL,
		name    TEXT NOT NULL,
		gave_up INTEGER NOT NULL
	)`,
	// Mail over Graph: a folder's Graph id, its delta link and the next uid the engine gives its
	// messages (the engine numbers a Graph folder's messages itself, never twice the same); a
	// message's Graph id and conversation. Both go with their folder or message. A queued change's
	// message's Graph id as it was, for a change whose message is gone here (a delete for good) or
	// has left the Graph copy it was (a sent draft). A send whose answer was lost (it may have
	// gone) is not tried again for a while: when it was lost last and first, the Graph draft it
	// was sending, whether it was the message's own send (no draft, never sent again), and the
	// drafts Graph had with its Message-ID before its first try made one (the owner's own, never
	// deleted).
	`CREATE TABLE graph_folder (
		folder   INTEGER PRIMARY KEY REFERENCES folder(id) ON DELETE CASCADE,
		account  TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		graph_id TEXT NOT NULL,
		link     TEXT,
		next_uid INTEGER NOT NULL DEFAULT 1,
		UNIQUE (account, graph_id)
	);
	CREATE TABLE graph_message (
		message      INTEGER PRIMARY KEY REFERENCES message(id) ON DELETE CASCADE,
		folder       INTEGER NOT NULL REFERENCES folder(id) ON DELETE CASCADE,
		graph_id     TEXT NOT NULL,
		conversation TEXT,
		UNIQUE (folder, graph_id)
	);
	CREATE INDEX graph_message_conversation ON graph_message(conversation);
	ALTER TABLE pending_action ADD COLUMN source_graph TEXT;
	ALTER TABLE pending_action ADD COLUMN answer_lost_at INTEGER;
	ALTER TABLE pending_action ADD COLUMN lost_draft TEXT;
	ALTER TABLE pending_action ADD COLUMN lost_since INTEGER;
	ALTER TABLE pending_action ADD COLUMN kept_drafts TEXT;
	ALTER TABLE pending_action ADD COLUMN lost_mail_send INTEGER NOT NULL DEFAULT 0`,
	// The server's id of a mail across its folders (Gmail's X-GM-MSGID, RFC 8474's EMAILID): one
	// mail in two folders is shown once.
	`ALTER TABLE message ADD COLUMN email_id TEXT NOT NULL DEFAULT '';
	CREATE INDEX message_email_id ON message(account, email_id) WHERE email_id != ''`,
	// The bodies fetched ahead: those still to fetch, by account and date, and those held, oldest
	// first, to make room.
	`CREATE INDEX message_without_body ON message(account, date) WHERE body IS NULL AND uid > 0;
	CREATE INDEX message_with_body ON message(date) WHERE body IS NOT NULL AND uid > 0;
	ALTER TABLE graph_folder ADD COLUMN delta_days INTEGER NOT NULL DEFAULT 0`,
	// A body found too large to fetch ahead, under which cap; when the owner last opened a message
	// (its body is spared when room is made); and the changes waiting by the message's place and id.
	`ALTER TABLE message ADD COLUMN too_large_mb INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE message ADD COLUMN opened_at INTEGER NOT NULL DEFAULT 0;
	CREATE INDEX pending_action_source ON pending_action(source_folder, source_uid);
	CREATE INDEX pending_action_message ON pending_action(json_extract(action, '$.message'))`,
	// Until when a message whose server gave it otherwise than whole is not fetched ahead.
	`ALTER TABLE message ADD COLUMN unfit_until INTEGER NOT NULL DEFAULT 0`,
	// A body let go of to make room: not fetched ahead again (it comes when the message is opened)
	// until how mail is fetched ahead changes.
	`ALTER TABLE message ADD COLUMN dropped INTEGER NOT NULL DEFAULT 0`,
	// The senders the owner always downloads pictures from: an address or a domain, lowercased.
	`CREATE TABLE picture_sender (sender TEXT PRIMARY KEY) WITHOUT ROWID`,
	// Decrypted mail is never stored decrypted: what was decrypted, and a draft to be encrypted,
	// kept encrypted (Sealer), the fingerprints search finds it by, and the search index's removed
	// words overwritten rather than left behind.
	`ALTER TABLE message ADD COLUMN sealed_subject BLOB;
	ALTER TABLE message ADD COLUMN sealed_preview BLOB;
	ALTER TABLE message ADD COLUMN sealed_body BLOB;
	CREATE TABLE sealed_word (
		message INTEGER NOT NULL REFERENCES message(id) ON DELETE CASCADE,
		field   INTEGER NOT NULL,
		word    BLOB NOT NULL,
		PRIMARY KEY (word, message)
	) WITHOUT ROWID;
	CREATE INDEX sealed_word_message ON sealed_word(message);
	INSERT INTO message_fts(message_fts, rank) VALUES('secure-delete', 1)`,
	// Whether the message is marked phishing: the server's $Phishing, or the owner's report.
	`ALTER TABLE message ADD COLUMN is_phishing INTEGER NOT NULL DEFAULT 0`,
	// A contact's place in a list in the order of the names shown (ContactDetails.NameKey); NULL
	// until the store fills it in Go (fillNameKeys), the key's folding being Go's.
	`ALTER TABLE contact ADD COLUMN name_key TEXT;
	CREATE INDEX contact_name ON contact(name_key, id)`,
	// What the server sent of a message besides its list facts: its size (RFC822.SIZE), its header
	// block as it came, and every keyword it carries (a JSON array, \Seen and \Flagged left to their
	// columns); its attachments as its structure names them, and the parts fetched by section to
	// show it before its whole body is held. How each folder is synced ('' its kind's default).
	`ALTER TABLE message ADD COLUMN size INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE message ADD COLUMN header BLOB;
	ALTER TABLE message ADD COLUMN keywords TEXT NOT NULL DEFAULT '[]';
	CREATE TABLE message_attachment (
		message INTEGER NOT NULL REFERENCES message(id) ON DELETE CASCADE,
		section TEXT NOT NULL,
		type    TEXT NOT NULL,
		name    TEXT NOT NULL,
		size    INTEGER NOT NULL,
		inline  INTEGER NOT NULL,
		PRIMARY KEY (message, section)
	);
	CREATE TABLE message_part (
		message INTEGER NOT NULL REFERENCES message(id) ON DELETE CASCADE,
		section TEXT NOT NULL,
		data    BLOB NOT NULL,
		decoded INTEGER NOT NULL,
		PRIMARY KEY (message, section)
	);
	ALTER TABLE folder ADD COLUMN sync_mode TEXT NOT NULL DEFAULT ''`,
	// Whether the owner is told of new mail in a folder besides the Inbox (the watch set), and
	// whether a folder is a view of the account's other folders (RFC 6154's \All), fetched last.
	`ALTER TABLE folder ADD COLUMN alerts INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE folder ADD COLUMN is_view INTEGER NOT NULL DEFAULT 0`,
	// Mail over JMAP: a folder's Mailbox id, the Email state its mail was last brought in step at
	// ('' for none: its mail is asked for whole) and the next uid the engine gives its messages
	// (numbered here, never twice the same, as over Graph); a message's Email id and the blob its
	// raw form is. One Email in several mailboxes is a row per folder, each with the Email's id.
	// Both go with their folder or message.
	`CREATE TABLE jmap_folder (
		folder   INTEGER PRIMARY KEY REFERENCES folder(id) ON DELETE CASCADE,
		account  TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		jmap_id  TEXT NOT NULL,
		state    TEXT NOT NULL DEFAULT '',
		next_uid INTEGER NOT NULL DEFAULT 1,
		UNIQUE (account, jmap_id)
	);
	CREATE TABLE jmap_message (
		message INTEGER PRIMARY KEY REFERENCES message(id) ON DELETE CASCADE,
		folder  INTEGER NOT NULL REFERENCES folder(id) ON DELETE CASCADE,
		jmap_id TEXT NOT NULL,
		blob_id TEXT NOT NULL DEFAULT '',
		UNIQUE (folder, jmap_id)
	);
	CREATE INDEX jmap_message_id ON jmap_message(jmap_id)`,
	// A change's message's Message-ID as it was queued: a change whose row goes here (a delete for
	// good) is still found by it on the server, over whichever protocol the account's mail comes
	// by when it is sent.
	`ALTER TABLE pending_action ADD COLUMN source_message_id TEXT`,
	// The changes queued of a kind (the folder changes, the drafts being sent or saved), found
	// without reading every change queued: a Mark all read queues thousands.
	`CREATE INDEX pending_action_kind ON pending_action(json_extract(action, '$.kind'), account)`,
	// The conversations a list shows and the folders' unread counts, kept on write by triggers; the
	// fill makes them for the mail held before (conversations.go).
	conversationsMigration(),
	// The people the owner exchanges mail with, each address's mail and the copy of a mail kept in
	// several folders that is shown, kept on write by triggers; the upkeep fills them for the mail
	// held before (people.go).
	peopleMigration(),
	// Bodies out of the rows: a message's body, header block and sealed body in a table of their
	// own, the row keeping a mark, the body's length and whether it is kept encrypted; the upkeep
	// moves the bodies held before (bodies.go).
	bodiesMigration(),
	// The rest of an owner's change to many messages still owed (mark all read, a sender's mail
	// sorted): kept as it begins, so a pause or the engine's end leaves it to finish later (rests.go).
	`CREATE TABLE owed_rest (
		id     INTEGER PRIMARY KEY,
		kind   TEXT NOT NULL,
		folder INTEGER NOT NULL DEFAULT 0,
		held   INTEGER NOT NULL DEFAULT 0,
		sender TEXT NOT NULL DEFAULT '',
		class  TEXT NOT NULL DEFAULT ''
	)`,
	// An Inbox's fill reads its mail newest first from where it stopped: a message of a thread it
	// has not recounted that comes to where it has been (re-dated, moved in or given another
	// thread) takes it back up to that message, so the thread is recounted before the Inbox is
	// marked filled (conversations.go).
	`CREATE TRIGGER conversation_fill_behind AFTER UPDATE OF folder, thread, date ON message
	WHEN OLD.folder IS NOT NEW.folder OR OLD.thread IS NOT NEW.thread OR OLD.date IS NOT NEW.date BEGIN
		UPDATE conversation_filled SET date = NEW.date, id = NEW.id + 1
		WHERE folder = NEW.folder AND done = 0 AND date IS NOT NULL AND (NEW.date, NEW.id) >= (date, id)
		AND NOT EXISTS (SELECT 1 FROM conversation_recounted r WHERE r.account = NEW.account AND r.thread = NEW.thread);
	END`,
	// The owner's calendar and contact reads a page: the conflicts and the queued changes by partial
	// indexes, the contacts holding an address by the address, an occurrence range and an event search walked in start order, bounded below by the
	// longest occurrence laid out (calendar_meta, kept by the layout from now on). The calendars'
	// and address books' tables are the owner's events and contacts, never the mail: built here in
	// milliseconds.
	`CREATE INDEX event_conflict ON event(id) WHERE conflict_json IS NOT NULL;
	CREATE INDEX contact_conflict ON contact(id) WHERE conflict_json IS NOT NULL;
	CREATE INDEX contact_pending ON contact(account) WHERE pending_change IS NOT NULL;
	CREATE INDEX contact_email_address ON contact_email(email);
	CREATE INDEX occurrence_when ON occurrence(start_utc, end_utc, event);
	DROP INDEX occurrence_start;
	INSERT OR REPLACE INTO calendar_meta (key, value)
		SELECT 'longestTimed', CAST(COALESCE(MAX(end_utc - start_utc), 0) AS TEXT) FROM occurrence WHERE all_day_start IS NULL;
	INSERT OR REPLACE INTO calendar_meta (key, value)
		SELECT 'longestAllDay', CAST(COALESCE(MAX(end_utc - start_utc), 0) AS TEXT) FROM occurrence WHERE all_day_start IS NOT NULL`,
	// Whether a subscribed calendar's name is the one its feed gave (someone else's text, framed for
	// an agent) until the owner names it; one kept before cannot tell, so it is taken as the feed's.
	`ALTER TABLE calendar_subscription ADD COLUMN name_from_feed INTEGER NOT NULL DEFAULT 1`,
	// The bodies still to fetch ahead of one folder (the folder on screen), newest first, sought in
	// that folder's own mail; and the invitations naming an event, which an event deleted sets to
	// none (ON DELETE SET NULL), sought rather than read whole.
	`CREATE INDEX message_without_body_folder ON message(folder, date) WHERE body IS NULL AND uid > 0;
	CREATE INDEX invitation_message_event ON invitation_message(event)`,
	// A message moved, and nothing else of it changed, moves its people's counts with it rather than
	// being counted out and in again (people.go).
	peopleMovedMigration(),
	// The attachment names a sync kept before it decoded them are decoded once by the upkeep.
	namesMigration,
	// What the bodies held come to, kept as they come and go rather than summed on every read.
	bodyTotalMigration(),
	// Whether each message is in the search index, and Junk out of it (searchable.go).
	searchedMigration(),
	// How far each alerting folder besides the Inbox has been announced, per kind of mark, as
	// notice_mark keeps the Inbox's; a folder's rows go with it.
	`CREATE TABLE notice_folder_mark (
		account      TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		kind         TEXT NOT NULL,
		folder       INTEGER NOT NULL REFERENCES folder(id) ON DELETE CASCADE,
		uid_validity INTEGER NOT NULL,
		last_uid     INTEGER NOT NULL,
		marked_at    INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (kind, folder)
	)`,
	// Whether a push registration's server side wakes the phone for the alerting folders too.
	`ALTER TABLE push_registration ADD COLUMN covers_folders INTEGER NOT NULL DEFAULT 0`,
	// Each account's blocked senders, the changes to them not yet on its server, the way they reach
	// Junk, and the messages the engine moved itself (blocks.go); an account's rows go with it.
	`CREATE TABLE blocked_sender (
		account    TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		address    TEXT NOT NULL,
		blocked_at INTEGER NOT NULL,
		PRIMARY KEY (account, address)
	) WITHOUT ROWID;
	CREATE TABLE blocked_change (
		account TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		address TEXT NOT NULL,
		remove  INTEGER NOT NULL,
		PRIMARY KEY (account, address)
	) WITHOUT ROWID;
	CREATE TABLE block_path (
		account     TEXT PRIMARY KEY REFERENCES account(id) ON DELETE CASCADE,
		path        TEXT NOT NULL,
		made_script INTEGER NOT NULL DEFAULT 0
	) WITHOUT ROWID;
	CREATE TABLE blocked_move (
		account    TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		message_id TEXT NOT NULL,
		moved_at   INTEGER NOT NULL,
		PRIMARY KEY (account, message_id)
	) WITHOUT ROWID;
	CREATE INDEX blocked_move_age ON blocked_move(account, moved_at)`,
	// How many looks in a row for an account's block path found a server that never answered.
	`ALTER TABLE block_path ADD COLUMN probe_timeouts INTEGER NOT NULL DEFAULT 0`,
	// Each event and contact carries the stamp of its last change a client is told of (born: the
	// stamp it was made with), from one count kept for both; a removed one leaves its last stamp in
	// stamp_gone. What changed since a mark is read by these, never by reading every row.
	`CREATE TABLE stamp_count (value INTEGER NOT NULL);
	INSERT INTO stamp_count (value) VALUES (0);
	CREATE TABLE stamp_gone (
		kind     TEXT NOT NULL,
		id       INTEGER NOT NULL,
		account  TEXT,
		calendar INTEGER NOT NULL DEFAULT 0,
		born     INTEGER NOT NULL,
		stamp    INTEGER NOT NULL
	);
	CREATE INDEX stamp_gone_stamp ON stamp_gone(stamp);
	ALTER TABLE event ADD COLUMN stamp INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE event ADD COLUMN born INTEGER NOT NULL DEFAULT 0;
	CREATE INDEX event_stamp ON event(account, stamp);
	ALTER TABLE contact ADD COLUMN stamp INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE contact ADD COLUMN born INTEGER NOT NULL DEFAULT 0;
	CREATE INDEX contact_stamp ON contact(account, stamp);
	CREATE TRIGGER event_stamp_born AFTER INSERT ON event BEGIN
		UPDATE stamp_count SET value = value + 1;
		UPDATE event SET stamp = (SELECT value FROM stamp_count), born = (SELECT value FROM stamp_count) WHERE id = NEW.id;
	END;
	CREATE TRIGGER event_stamp_changed AFTER UPDATE ON event
	WHEN OLD.etag IS NOT NEW.etag OR OLD.series_json IS NOT NEW.series_json OR OLD.pending_json IS NOT NEW.pending_json
		OR OLD.conflict_json IS NOT NEW.conflict_json OR OLD.change_failed IS NOT NEW.change_failed
		OR OLD.hidden IS NOT NEW.hidden OR OLD.failed_reply_json IS NOT NEW.failed_reply_json
		OR OLD.server_replied_json IS NOT NEW.server_replied_json OR OLD.revision IS NOT NEW.revision
	BEGIN
		UPDATE stamp_count SET value = value + 1;
		UPDATE event SET stamp = (SELECT value FROM stamp_count) WHERE id = NEW.id;
	END;
	CREATE TRIGGER event_stamp_gone AFTER DELETE ON event BEGIN
		UPDATE stamp_count SET value = value + 1;
		INSERT INTO stamp_gone (kind, id, account, calendar, born, stamp)
			VALUES ('event', OLD.id, OLD.account, OLD.calendar, OLD.born, (SELECT value FROM stamp_count));
		DELETE FROM stamp_gone WHERE stamp < (SELECT value FROM stamp_count) - 1000000;
	END;
	CREATE TRIGGER contact_stamp_born AFTER INSERT ON contact BEGIN
		UPDATE stamp_count SET value = value + 1;
		UPDATE contact SET stamp = (SELECT value FROM stamp_count), born = (SELECT value FROM stamp_count) WHERE id = NEW.id;
	END;
	CREATE TRIGGER contact_stamp_changed AFTER UPDATE ON contact
	WHEN OLD.etag IS NOT NEW.etag OR OLD.details_json IS NOT NEW.details_json OR OLD.pending_change IS NOT NEW.pending_change
		OR OLD.conflict_json IS NOT NEW.conflict_json OR OLD.change_failed IS NOT NEW.change_failed
		OR OLD.photo_failed IS NOT NEW.photo_failed OR OLD.photo IS NOT NEW.photo OR OLD.revision IS NOT NEW.revision
	BEGIN
		UPDATE stamp_count SET value = value + 1;
		UPDATE contact SET stamp = (SELECT value FROM stamp_count) WHERE id = NEW.id;
	END;
	CREATE TRIGGER contact_stamp_gone AFTER DELETE ON contact BEGIN
		UPDATE stamp_count SET value = value + 1;
		INSERT INTO stamp_gone (kind, id, account, born, stamp)
			VALUES ('contact', OLD.id, OLD.account, OLD.born, (SELECT value FROM stamp_count));
		DELETE FROM stamp_gone WHERE stamp < (SELECT value FROM stamp_count) - 1000000;
	END`,
	// A contact whose details were written since they were last read back is marked, so the
	// details that cannot be read are found among those alone (UnreadableContacts).
	`ALTER TABLE contact ADD COLUMN details_check INTEGER NOT NULL DEFAULT 1;
	CREATE INDEX contact_details_check ON contact(account) WHERE details_check = 1;
	CREATE TRIGGER contact_details_written AFTER UPDATE OF details_json ON contact WHEN NEW.details_check = 0 BEGIN
		UPDATE contact SET details_check = 1 WHERE id = NEW.id;
	END`,
	// Whether an account's server offers push, as a method last answered it for the server named.
	`CREATE TABLE push_offer (
		account  TEXT PRIMARY KEY REFERENCES account(id) ON DELETE CASCADE,
		server   TEXT NOT NULL,
		offered  INTEGER NOT NULL,
		until    INTEGER NOT NULL
	)`,
	// Each account's automatic replies as last read from its server (with the way they reach it),
	// and the owner's change not yet written (autoreplies.go); an account's rows go with it.
	`CREATE TABLE auto_replies (
		account TEXT PRIMARY KEY REFERENCES account(id) ON DELETE CASCADE,
		path    TEXT NOT NULL DEFAULT '',
		state   TEXT NOT NULL DEFAULT '{}',
		refused TEXT NOT NULL DEFAULT ''
	) WITHOUT ROWID;
	CREATE TABLE auto_reply_change (
		account   TEXT PRIMARY KEY REFERENCES account(id) ON DELETE CASCADE,
		setting   TEXT NOT NULL,
		queued_at INTEGER NOT NULL
	) WITHOUT ROWID`,
	// The lists the owner unsubscribed from, per account, by the list's key (model.Unsubscribe's
	// List) and when; an account's rows go with it (unsubscribed.go).
	`CREATE TABLE unsubscribed (
		account TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		list    TEXT NOT NULL,
		at      INTEGER NOT NULL,
		PRIMARY KEY (account, list)
	) WITHOUT ROWID`,
	joinsMigration,
	graphRefetchMigration,
	// Proposals of a new time (proposals.go): each guest's for the owner's meeting, and the
	// owner's own on an invitation; counter_sent is the revision up to which an answer's COUNTER
	// mail was queued, as reply_sent is its REPLY's; an invitation's forwarded_by is the guest who
	// passed it on.
	`CREATE TABLE proposal (
		event      INTEGER NOT NULL REFERENCES event(id) ON DELETE CASCADE,
		guest      TEXT NOT NULL,
		scope      TEXT NOT NULL,
		start_json TEXT NOT NULL,
		end_json   TEXT NOT NULL,
		note       TEXT NOT NULL DEFAULT '',
		sequence   INTEGER NOT NULL,
		stamp      INTEGER,
		by_mail    INTEGER NOT NULL DEFAULT 0,
		declined   INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (event, guest, scope)
	);
	CREATE TABLE own_proposal (
		event      INTEGER NOT NULL REFERENCES event(id) ON DELETE CASCADE,
		scope      TEXT NOT NULL,
		start_json TEXT NOT NULL,
		end_json   TEXT NOT NULL,
		note       TEXT NOT NULL DEFAULT '',
		sequence   INTEGER NOT NULL,
		declined   INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (event, scope)
	);
	ALTER TABLE event ADD COLUMN counter_sent INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE invitation_message ADD COLUMN forwarded_by TEXT;`,
	// Graph's events fetched before allowNewTimeProposals was asked for are fetched once more, and
	// the others' objects read once more for X-MICROSOFT-DISALLOW-COUNTER.
	graphRefetchMigration,
	proposalsFillMigration,
	// Whether a server offers push is asked only when push is switched on, so no answer is kept.
	`DROP TABLE push_offer`,
	// The journal keeps each failure's class (model.FailureClass) in place of whether it was
	// retryable. An entry kept before reads its class from what it said then: a sign-in's codes are
	// sign_in, a retryable failure passing, any other failure refused.
	`ALTER TABLE diagnostics_journal ADD COLUMN class TEXT NOT NULL DEFAULT '';
	UPDATE diagnostics_journal SET class = CASE
		WHEN code = '' OR area = 'push' THEN ''
		WHEN code IN ('no_password', 'needs_sign_in', 'imap.authentication_failed', 'dav.unauthorized',
			'graph.unauthorized', 'jmap.auth') OR code LIKE 'smtp.authentication_failed%' THEN 'sign_in'
		WHEN retryable != 0 THEN 'passing'
		ELSE 'refused' END;
	ALTER TABLE diagnostics_journal DROP COLUMN retryable`,
	// A journal entry counts the same failures after it that were not kept as entries of their own
	// (diagnostics.Repeat): the summary counts every one.
	`ALTER TABLE diagnostics_journal ADD COLUMN repeats INTEGER NOT NULL DEFAULT 0`,
	// When each queued change was queued, in Unix nanoseconds; 0 for one queued before it was kept.
	`ALTER TABLE pending_action ADD COLUMN queued_at INTEGER NOT NULL DEFAULT 0`,
	// An owner's queued event or contact change keeps since when it waits, in Unix nanoseconds (to
	// the millisecond), set as the change is queued (an edit to one waiting keeps it); 0 for one
	// queued before it was kept. code is the last try's the server could not take (davqueue.go).
	`ALTER TABLE event ADD COLUMN queued_at INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE event ADD COLUMN code TEXT NOT NULL DEFAULT '';
	ALTER TABLE contact ADD COLUMN queued_at INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE contact ADD COLUMN code TEXT NOT NULL DEFAULT '';
	CREATE TRIGGER event_queued AFTER INSERT ON event WHEN NEW.pending_json IS NOT NULL BEGIN
		UPDATE event SET queued_at = CAST(unixepoch('subsec') * 1000 AS INTEGER) * 1000000, code = '' WHERE id = NEW.id;
	END;
	CREATE TRIGGER event_queued_again AFTER UPDATE OF pending_json ON event
		WHEN OLD.pending_json IS NULL AND NEW.pending_json IS NOT NULL BEGIN
		UPDATE event SET queued_at = CAST(unixepoch('subsec') * 1000 AS INTEGER) * 1000000, code = '' WHERE id = NEW.id;
	END;
	CREATE TRIGGER contact_queued AFTER INSERT ON contact WHEN NEW.pending_change IS NOT NULL BEGIN
		UPDATE contact SET queued_at = CAST(unixepoch('subsec') * 1000 AS INTEGER) * 1000000, code = '' WHERE id = NEW.id;
	END;
	CREATE TRIGGER contact_queued_again AFTER UPDATE OF pending_change ON contact
		WHEN OLD.pending_change IS NULL AND NEW.pending_change IS NOT NULL BEGIN
		UPDATE contact SET queued_at = CAST(unixepoch('subsec') * 1000 AS INTEGER) * 1000000, code = '' WHERE id = NEW.id;
	END;`,
}

// ensured are tables made at every open where missing, outside the numbered migrations: a fix on
// main adds its table here, so main's numbered list stays a prefix of the beta branches' (a
// numbered migration on both would take the same number for different changes).
var ensured = []string{
	// What push renewal keeps of an account it could not make push for again (pushretry.go).
	`CREATE TABLE IF NOT EXISTS push_retry (
		account     TEXT PRIMARY KEY REFERENCES account(id) ON DELETE CASCADE,
		failures    INTEGER NOT NULL,
		not_set_up  INTEGER NOT NULL,
		next_at     INTEGER NOT NULL,
		refused     TEXT NOT NULL,
		evidence_at INTEGER NOT NULL
	)`,
	// When an owner's queued event or contact change last had a try counted (davqueue.go).
	`CREATE TABLE IF NOT EXISTS event_try (
		event      INTEGER PRIMARY KEY REFERENCES event(id) ON DELETE CASCADE,
		counted_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS contact_try (
		contact    INTEGER PRIMARY KEY REFERENCES contact(id) ON DELETE CASCADE,
		counted_at INTEGER NOT NULL
	)`,
	// A queued send its SMTP server deferred (a 4xx): how many of its tries counted, at most one per
	// gap, and when the last did (unix seconds); it goes with the send (queue.go NoteDeferredSend).
	`CREATE TABLE IF NOT EXISTS send_deferral (
		action     INTEGER PRIMARY KEY REFERENCES pending_action(id) ON DELETE CASCADE,
		deferrals  INTEGER NOT NULL,
		counted_at INTEGER NOT NULL
	)`,
	// Each account being removed: how many messages it had when its removal began, and how many of
	// them are deleted (RemoveAccountTelling), kept as the groups go so a list of the accounts reads
	// them rather than counting; the row goes with the account.
	`CREATE TABLE IF NOT EXISTS account_leaving (
		account TEXT PRIMARY KEY REFERENCES account(id) ON DELETE CASCADE,
		total   INTEGER NOT NULL,
		deleted INTEGER NOT NULL DEFAULT 0
	)`,
	// Each account the owner turned off on this device (accountoff.go): kept, but neither synced
	// nor shown here. It is this device's alone, and goes with the account.
	`CREATE TABLE IF NOT EXISTS account_off (
		account TEXT PRIMARY KEY REFERENCES account(id) ON DELETE CASCADE
	)`,
	// Nothing is queued for an account turned off on this device: it would wait unseen (ErrAccountOff).
	`CREATE TRIGGER IF NOT EXISTS account_off_action BEFORE INSERT ON pending_action
		WHEN NEW.account IN (SELECT account FROM account_off)
		BEGIN SELECT RAISE(ABORT, '` + accountOffRaise + `'); END`,
	`CREATE TRIGGER IF NOT EXISTS account_off_event_new BEFORE INSERT ON event
		WHEN NEW.pending_json IS NOT NULL AND NEW.account IN (SELECT account FROM account_off)
		BEGIN SELECT RAISE(ABORT, '` + accountOffRaise + `'); END`,
	`CREATE TRIGGER IF NOT EXISTS account_off_event BEFORE UPDATE OF pending_json ON event
		WHEN NEW.pending_json IS NOT NULL AND NEW.account IN (SELECT account FROM account_off)
		BEGIN SELECT RAISE(ABORT, '` + accountOffRaise + `'); END`,
	`CREATE TRIGGER IF NOT EXISTS account_off_contact_new BEFORE INSERT ON contact
		WHEN NEW.pending_change IS NOT NULL AND NEW.account IN (SELECT account FROM account_off)
		BEGIN SELECT RAISE(ABORT, '` + accountOffRaise + `'); END`,
	`CREATE TRIGGER IF NOT EXISTS account_off_contact BEFORE UPDATE OF pending_change ON contact
		WHEN NEW.pending_change IS NOT NULL AND NEW.account IN (SELECT account FROM account_off)
		BEGIN SELECT RAISE(ABORT, '` + accountOffRaise + `'); END`,
	// An account's invitations by an index of their own: their intake looks for those not taken
	// on every calendar refresh (InvitationsAwaitingIntake), which read every message of the
	// account without it.
	`CREATE INDEX IF NOT EXISTS message_invitation ON message(account, date, id) WHERE is_invitation = 1`,
}

// ErrNewerSchema is a database a newer Outwright has migrated: this one does not know its schema
// and does not open it.
var ErrNewerSchema = errors.New("store: the database was made by a newer Outwright; update Outwright to open it")

// migrate applies the migrations not applied yet, in one write transaction taken up front, so
// two processes opening the same database never both migrate it.
func (s *Store) migrate() error {
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("store: migrations: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("store: migrations: %w", err)
	}
	if err := applyMigrations(ctx, conn); err != nil {
		_, _ = conn.ExecContext(ctx, `ROLLBACK`)
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		_, _ = conn.ExecContext(ctx, `ROLLBACK`)
		return fmt.Errorf("store: migrations: %w", err)
	}
	return nil
}

func applyMigrations(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY)`); err != nil {
		return fmt.Errorf("store: migrations: %w", err)
	}
	var done int
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&done); err != nil {
		return fmt.Errorf("store: migrations: %w", err)
	}
	if done > len(migrations) {
		return ErrNewerSchema
	}
	for v := done + 1; v <= len(migrations); v++ {
		if _, err := conn.ExecContext(ctx, migrations[v-1]); err != nil {
			return fmt.Errorf("store: migration %d: %w", v, err)
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO schema_migrations (version) VALUES (?)`, v); err != nil {
			return fmt.Errorf("store: migration %d: %w", v, err)
		}
	}
	all := ensured
	// The accounts' people rest on the people's fill, there from its migration on: a store opened
	// at an older schema (a test of an old migration) has neither.
	var filled int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'store_fill'`).
		Scan(&filled); err != nil {
		return fmt.Errorf("store: migrations: %w", err)
	}
	if filled > 0 {
		all = append(slices.Clone(ensured), peopleAccountEnsured...)
	}
	for _, table := range all {
		if _, err := conn.ExecContext(ctx, table); err != nil {
			return fmt.Errorf("store: ensured table: %w", err)
		}
	}
	return nil
}
