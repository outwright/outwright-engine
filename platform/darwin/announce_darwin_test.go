// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"net/url"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/platform"
)

var _ platform.Announcer = (*Notifier)(nil)

// A click on a new-mail notice opens the app on its message; on the summary, on the account's
// Inbox; on a reminder, on its event (with its occurrence). Each opens the app's own outwright: link.
func TestAClickOpensTheAppOnWhatItNames(t *testing.T) {
	for _, c := range []struct {
		info map[string]string
		host string
		want map[string]string
	}{
		{map[string]string{"account": "a1", "message": "m7"}, "message", map[string]string{"account": "a1", "message": "m7"}},
		{map[string]string{"account": "a1"}, "message", map[string]string{"account": "a1"}},
		{map[string]string{"account": "a1", "calendar": "c2", "event": "e3", "occurrence": "o4", "start": "1"}, "event",
			map[string]string{"account": "a1", "calendar": "c2", "event": "e3", "occurrence": "o4"}},
	} {
		link, ok := clickURL(c.info)
		if !ok {
			t.Fatalf("%v opens nothing", c.info)
		}
		u, err := url.Parse(link)
		if err != nil || u.Scheme != "outwright" || u.Host != c.host {
			t.Fatalf("%v opens %q", c.info, link)
		}
		q := u.Query()
		if len(q) != len(c.want) {
			t.Fatalf("%v opens %q", c.info, link)
		}
		for k, v := range c.want {
			if q.Get(k) != v {
				t.Fatalf("%v opens %q", c.info, link)
			}
		}
	}
}

// A notice that names no account (another program's, a malformed one) opens nothing.
func TestAClickOnNothingKnownOpensNothing(t *testing.T) {
	for _, info := range []map[string]string{nil, {}, {"message": "m1"}, {"account": ""}} {
		if link, ok := clickURL(info); ok {
			t.Fatalf("%v opens %q", info, link)
		}
	}
}

// The app the daemon belongs to is the app whose Contents/Helpers holds the daemon's bundle; a
// daemon elsewhere belongs to none.
func TestTheDaemonsAppHoldsItInItsHelpers(t *testing.T) {
	if got, ok := appOf("/Applications/Outwright.app/Contents/Helpers/Outwright Daemon.app"); !ok || got != "/Applications/Outwright.app" {
		t.Fatalf("got %q %v", got, ok)
	}
	for _, other := range []string{"/Applications/Outwright Daemon.app", "/tmp/x/Helpers/D.app", ""} {
		if got, ok := appOf(other); ok {
			t.Fatalf("%q belongs to %q", other, got)
		}
	}
}

// A reminder comes quietly when Do Not Disturb holds both now and when it fires, as the phone's;
// one firing after its end comes as any other.
func TestAReminderUnderDoNotDisturbComesQuietly(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	end := now.Add(time.Hour)
	quiet := func(at time.Time) bool { return at.Before(end) }
	if !quietAt(quiet, now, now.Add(30*time.Minute)) {
		t.Fatal("a reminder within Do Not Disturb is not quiet")
	}
	if quietAt(quiet, now, now.Add(2*time.Hour)) {
		t.Fatal("a reminder after Do Not Disturb's end is quiet")
	}
	if quietAt(nil, now, now) {
		t.Fatal("without Do Not Disturb a reminder is quiet")
	}
}

// Started to ask for permission and nothing else (the app opens the daemon's bundle so), and only so.
func TestOnlyTheAskArgumentAsks(t *testing.T) {
	if !asking([]string{"outwrightd", AskNotifications}) {
		t.Fatal("the ask argument does not ask")
	}
	for _, args := range [][]string{{"outwrightd"}, {"outwrightd", "--version"}, {"outwrightd", AskNotifications, "x"}} {
		if asking(args) {
			t.Fatalf("%v asks", args)
		}
	}
}
