// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"encoding/json"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// Software is what an account's servers said they run when they were last asked: the IMAP
// server's ID (RFC 2971, its name and version) and the CalDAV and CardDAV servers' Server header,
// each the server's text, empty where it said nothing. It is kept with the account, for the
// servers it was asked of, so a read answers it without asking anyone.
type Software struct {
	MailName    string `json:"mail_name,omitempty"`
	MailVersion string `json:"mail_version,omitempty"`
	Calendars   string `json:"calendars,omitempty"`
	Contacts    string `json:"contacts,omitempty"`
	// Servers is whom it was asked of (softwareServers); At when. Retryable is a check some server
	// did not answer (what was learned of it before kept), asked again after softwareRetry.
	Servers   string    `json:"servers"`
	At        time.Time `json:"at"`
	Retryable bool      `json:"retryable,omitempty"`
	// Checking is the servers being asked after this answer, so it may be what was kept before:
	// never kept, only answered.
	Checking bool `json:"-"`
}

// settingSoftware is the account setting Software is kept under.
const settingSoftware = "server_software"

// softwareFresh is how long what was learned stands before the servers are asked again.
const softwareFresh = 24 * time.Hour

// softwareRetry is how long a check that some server did not answer stands before they are asked
// again.
const softwareRetry = 15 * time.Minute

// softwareCheckTime bounds one check of the servers.
const softwareCheckTime = 2 * time.Minute

// softwareServers is whom the account's software is asked of: its IMAP server, and its CalDAV and
// CardDAV addresses.
func softwareServers(a model.Account) string {
	return a.IMAP.Host + " " + a.CalDAV + " " + a.CardDAV
}

// Software is what the account's servers said they run when last asked, answered at once from
// what is kept (nothing for servers never asked). When nothing is kept for its servers now, or
// what is is older than softwareFresh, they are asked again in the background, one check at a
// time per account: mailID asks the IMAP server's ID (on the account's own connection, or a JMAP account's on one of
// its own before sign-in), and each
// DAV server is asked as davSoftware does. Checking says whether a check is under way when it
// answers.
func (s *Service) Software(ctx context.Context, a model.Account, mailID func(context.Context) (map[string]string, error)) Software {
	kept, ok := s.keptSoftware(ctx, a)
	fresh, now := softwareFresh, s.now()
	if kept.Retryable {
		fresh = softwareRetry
	}
	checking := false
	if !ok || now.Sub(kept.At) >= fresh || kept.At.After(now) {
		checking = s.checkSoftware(ctx, a, kept, mailID)
		if s.afterCheckStarts != nil {
			s.afterCheckStarts()
		}
	}
	if !ok {
		kept = Software{}
	}
	kept.Checking = checking
	return kept
}

// SoftwareChecked is Software once no check of the account is under way: servers that have to be
// asked have answered. It stops waiting when ctx ends, and answers what is kept then.
func (s *Service) SoftwareChecked(ctx context.Context, a model.Account, mailID func(context.Context) (map[string]string, error)) Software {
	answered := s.Software(ctx, a, mailID)
	if !answered.Checking {
		return answered
	}
	s.softwareMu.Lock()
	done := s.checking[a.ID]
	s.softwareMu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return answered
		}
	}
	kept, ok := s.keptSoftware(context.WithoutCancel(ctx), a)
	if !ok {
		return Software{}
	}
	return kept
}

// keptSoftware is what is kept of the account's servers' software, when it is of the servers the
// account has now.
func (s *Service) keptSoftware(ctx context.Context, a model.Account) (Software, bool) {
	text, ok, err := s.Store.AccountSetting(ctx, a.ID, settingSoftware)
	if err != nil || !ok {
		return Software{}, false
	}
	var kept Software
	if json.Unmarshal([]byte(text), &kept) != nil || kept.Servers != softwareServers(a) {
		return Software{}, false
	}
	return kept, true
}

// checkSoftware asks the account's servers what they run, in the background, apart from ctx's
// end, and keeps it; nothing when a check of the account is under way. A server that could not be
// asked keeps what kept had learned of it, and the servers are asked again after softwareRetry. A
// check the work behind ends (a suspension) keeps nothing. It says whether a check of the account
// is under way, this one or one before it, decided under the lock that starts it, so a check that
// ends at once still counts.
func (s *Service) checkSoftware(ctx context.Context, a model.Account, kept Software, mailID func(context.Context) (map[string]string, error)) bool {
	s.softwareMu.Lock()
	defer s.softwareMu.Unlock()
	if s.checking[a.ID] != nil {
		return true
	}
	if s.checking == nil {
		s.checking = map[model.AccountID]chan struct{}{}
	}
	done := make(chan struct{})
	started := s.behind().Go(ctx, func(behind context.Context) {
		defer func() {
			s.softwareMu.Lock()
			delete(s.checking, a.ID)
			s.softwareMu.Unlock()
			close(done)
		}()
		check, cancel := context.WithTimeout(behind, softwareCheckTime)
		defer cancel()
		found := Software{Servers: softwareServers(a), At: s.now(), MailName: kept.MailName, MailVersion: kept.MailVersion}
		if fields, err := mailID(check); err == nil {
			found.MailName, found.MailVersion = fields["name"], fields["version"]
		} else {
			found.Retryable = true
		}
		var err error
		if found.Calendars, err = s.davSoftware(check, a, CalDAV); err != nil {
			found.Calendars, found.Retryable = kept.Calendars, true
		}
		if found.Contacts, err = s.davSoftware(check, a, CardDAV); err != nil {
			found.Contacts, found.Retryable = kept.Contacts, true
		}
		if behind.Err() != nil {
			return
		}
		if b, err := json.Marshal(found); err == nil {
			_ = s.Store.SetAccountSetting(behind, a.ID, settingSoftware, string(b))
		}
	})
	if started {
		s.checking[a.ID] = done
	}
	return started
}

func (s *Service) behind() *model.Behind {
	if s.Behind != nil {
		return s.Behind
	}
	return &s.ownBehind
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}
