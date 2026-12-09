// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"slices"
	"testing"
	"time"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/protocol"
)

// searchAll is every page of mail.search with these params, each next page asked with its cursor
// alone: the subjects, in the order found.
func (f *fixture) searchAll(params map[string]string) []string {
	f.t.Helper()
	var out []string
	a, res := answer[mailcmd.SearchAnswer](f, "mail.search", params, "")
	for range 100 {
		out = append(out, subjectsOf(a.Messages)...)
		if res.Next == "" {
			return out
		}
		a, res = answer[mailcmd.SearchAnswer](f, "mail.search", nil, res.Next)
	}
	f.t.Fatal("the search never ended")
	return nil
}

// A search for a person by all of their addresses finds the mail of any of them in one search,
// paged with one limit: from them, to them, or either; and their files too.
func TestSearchPeopleMatchesAnyAddress(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "From Bo", from: "Bo Ek <bo@example.org>", attachment: "report.pdf"})
	f.deliver(letter{subject: "From Bo at work", from: "Bo Ek <bo.ek@work.example.org>"})
	f.deliver(letter{subject: "From Anna", from: "Anna <anna@example.org>", attachment: "other.pdf"})
	f.deliver(letter{subject: "To Bo", from: "Anna <anna@example.org>", to: "Bo <bo@example.org>"})
	f.connect()
	bo := "bo@example.org,BO.EK@work.example.org"
	for _, c := range []struct {
		direction string
		want      []string
	}{
		{"from", []string{"From Bo at work", "From Bo"}},
		{"to", []string{"To Bo"}},
		{"", []string{"To Bo", "From Bo at work", "From Bo"}},
	} {
		params := map[string]string{"people": bo, "limit": "1"}
		if c.direction != "" {
			params["direction"] = c.direction
		}
		if got := f.searchAll(params); !slices.Equal(got, c.want) {
			t.Errorf("direction %q: found %q, want %q", c.direction, got, c.want)
		}
	}

	for _, s := range []string{"From Bo", "From Anna"} {
		if _, err := f.run("mail.read", map[string]string{"id": f.idOf(s)}, ""); err != nil {
			t.Fatal(err)
		}
	}
	files, _ := answer[mailcmd.FilesAnswer](f, "mail.files", map[string]string{"people": bo, "direction": "from"}, "")
	if len(files.Files) != 1 || files.Files[0].Name != "report.pdf" {
		t.Errorf("their files %+v", files.Files)
	}

	if _, err := f.run("mail.search", map[string]string{"people": "Bo Ek"}, ""); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a person named by no address: %v", err)
	}
}

// A search on the servers for a person asks for the mail of each of their addresses.
func TestSearchOnTheServersAsksForEveryAddress(t *testing.T) {
	f := newFixture(t)
	long := time.Now().AddDate(-2, 0, 0)
	f.deliver(letter{subject: "From Bo long ago", from: "Bo Ek <bo@example.org>", at: long})
	f.deliver(letter{subject: "From Bo at work long ago", from: "Bo Ek <bo.ek@work.example.org>", at: long.Add(time.Hour)})
	f.deliver(letter{subject: "From Eva long ago", from: "Eva <eva@example.org>", at: long.Add(2 * time.Hour)})
	f.deliver(letter{subject: "Now", from: "Eva <eva@example.org>"})
	f.connect()
	a, _ := answer[mailcmd.SearchAnswer](f, "mail.search",
		map[string]string{"people": "bo@example.org,bo.ek@work.example.org", "direction": "from", "server": "yes"}, "")
	if got, want := subjectsOf(a.Messages), []string{"From Bo at work long ago", "From Bo long ago"}; !slices.Equal(got, want) {
		t.Errorf("on the servers: %q, want %q", got, want)
	}
}

// The structured params find what the search language finds for the same ask; typed words are
// searched as words, never read as keys; and the params narrow a query given beside them.
func TestSearchParamsMatchTheQuery(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Quarterly report", at: base.AddDate(0, 0, -10)})
	f.deliver(letter{subject: "Report draft", flags: []string{`\Seen`, `\Flagged`}, attachment: "draft.pdf"})
	f.deliver(letter{subject: "Lunch", flags: []string{`\Seen`}, at: base.AddDate(0, 0, -20)})
	f.deliver(letter{subject: "Meeting at 10:30"})
	f.deliverTo("Archive", letter{subject: "Old report", at: base.AddDate(0, 0, -30)})
	f.connect()
	f.env.Sync(t)
	day := base.AddDate(0, 0, -5).Format(time.DateOnly)
	for _, c := range []struct {
		params map[string]string
		query  string
	}{
		{map[string]string{"text": "report"}, "report"},
		{map[string]string{"unread": "yes"}, "is:unread"},
		{map[string]string{"unread": "no"}, "is:read"},
		{map[string]string{"flagged": "yes"}, "is:flagged"},
		{map[string]string{"attachment": "yes"}, "has:attachment"},
		{map[string]string{"before": day}, "before:" + day},
		{map[string]string{"text": "report", "before": day, "unread": "yes"}, "report before:" + day + " is:unread"},
		{map[string]string{"text": "10:30 meeting"}, `"10:30" meeting`},
		{map[string]string{"query": "folder:inbox", "text": "report"}, "folder:inbox report"},
	} {
		got, want := f.searchAll(c.params), f.searchAll(map[string]string{"query": c.query})
		if len(want) == 0 || !slices.Equal(got, want) {
			t.Errorf("%v found %q; %q finds %q", c.params, got, c.query, want)
		}
	}
	if got := f.searchAll(map[string]string{"text": "subject:Lunch"}); len(got) != 0 {
		t.Errorf("typed words read as a key: %q", got)
	}
}
