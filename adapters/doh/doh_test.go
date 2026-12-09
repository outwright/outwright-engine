// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package doh

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// seen is what a fake DoH server was asked.
type seen struct {
	mu       sync.Mutex
	requests []*http.Request
}

func (s *seen) add(r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r.Clone(context.Background()))
}

func (s *seen) all() []*http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*http.Request(nil), s.requests...)
}

// serve answers every request with status and body, and records it.
func serve(t *testing.T, status int, body func(w http.ResponseWriter)) (*seen, string) {
	t.Helper()
	log := &seen{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(r)
		w.Header().Set("Content-Type", "application/dns-json")
		w.WriteHeader(status)
		body(w)
	}))
	t.Cleanup(srv.Close)
	return log, srv.URL + "/dns-query"
}

func text(s string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { _, _ = w.Write([]byte(s)) }
}

func TestARequestCarriesOnlyTheNameAndType(t *testing.T) {
	log, endpoint := serve(t, 200, text(`{"Status":0,"Answer":[{"type":33,"data":"0 0 993 mail.example.org."}]}`))
	jar := cookieJar{}
	client := &http.Client{Jar: jar}
	r := newResolver(client, endpoint)
	records, err := r.SRV(context.Background(), "_imaps._tcp.example.org")
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0] != (SRV{Target: "mail.example.org.", Port: 993, Priority: 0}) {
		t.Fatalf("records = %+v", records)
	}
	reqs := log.all()
	if len(reqs) != 1 {
		t.Fatalf("%d requests", len(reqs))
	}
	req := reqs[0]
	if req.Method != http.MethodGet || req.URL.Path != "/dns-query" {
		t.Errorf("%s %s", req.Method, req.URL.Path)
	}
	want := url.Values{"name": {"_imaps._tcp.example.org"}, "type": {"SRV"}}
	if got := req.URL.Query(); len(got) != 2 || got.Get("name") != want.Get("name") || got.Get("type") != want.Get("type") {
		t.Errorf("query = %v", got)
	}
	if req.Header.Get("Cookie") != "" {
		t.Errorf("a cookie was sent: %q", req.Header.Get("Cookie"))
	}
	if req.Header.Get("Accept-Language") != "" {
		t.Errorf("a language was sent: %q", req.Header.Get("Accept-Language"))
	}
	if ua := req.Header.Get("User-Agent"); ua != "Outwright" {
		t.Errorf("User-Agent = %q", ua)
	}
}

// cookieJar offers a cookie for every request, which must never be sent.
type cookieJar struct{}

func (cookieJar) SetCookies(*url.URL, []*http.Cookie) {}
func (cookieJar) Cookies(*url.URL) []*http.Cookie {
	return []*http.Cookie{{Name: "tracking", Value: "owner"}}
}

func TestMailExchangersAreAskedForByName(t *testing.T) {
	log, endpoint := serve(t, 200, text(`{"Status":0,"Answer":[{"type":15,"data":"10 Mail.Example.org."}]}`))
	r := newResolver(nil, endpoint)
	got, err := r.MX(context.Background(), "example.org")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (MX{Host: "mail.example.org", Preference: 10}) {
		t.Fatalf("MX = %+v", got)
	}
	q := log.all()[0].URL.Query()
	if q.Get("name") != "example.org" || q.Get("type") != "MX" || len(q) != 2 {
		t.Errorf("query = %v", q)
	}
}

func TestAnOversizedAnswerIsCutOffAndEmpty(t *testing.T) {
	_, endpoint := serve(t, 200, func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(`{"Status":0,"Answer":[{"type":33,"data":"0 0 993 mail.example.org."}],"pad":"`))
		chunk := []byte(strings.Repeat("x", 64<<10))
		for range 160 { // 10 MB
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
		_, _ = w.Write([]byte(`"}`))
	})
	got, err := newResolver(nil, endpoint).SRV(context.Background(), "_imaps._tcp.example.org")
	if err != nil || len(got) != 0 {
		t.Fatalf("SRV = %+v, %v", got, err)
	}
}

func TestANon200AnswerIsEmpty(t *testing.T) {
	_, endpoint := serve(t, 500, text(`{"Status":0,"Answer":[{"type":33,"data":"0 0 993 mail.example.org."}]}`))
	got, err := newResolver(nil, endpoint).SRV(context.Background(), "_imaps._tcp.example.org")
	if err != nil || len(got) != 0 {
		t.Fatalf("SRV = %+v, %v", got, err)
	}
}

func TestARedirectIsNotFollowed(t *testing.T) {
	_, target := serve(t, 200, text(`{"Status":0,"Answer":[{"type":33,"data":"0 0 993 mail.example.org."}]}`))
	srv := httptest.NewServer(http.RedirectHandler(target+"?name=_imaps._tcp.example.org&type=SRV", http.StatusFound))
	t.Cleanup(srv.Close)
	got, err := newResolver(nil, srv.URL+"/dns-query").SRV(context.Background(), "_imaps._tcp.example.org")
	if err != nil || len(got) != 0 {
		t.Fatalf("SRV = %+v, %v", got, err)
	}
}

func TestANameThatIsNoHostNameIsNotAsked(t *testing.T) {
	log, endpoint := serve(t, 200, text(`{}`))
	for _, name := range []string{"a b\r\n", "", "-x.example", "a..example"} {
		got, err := newResolver(nil, endpoint).SRV(context.Background(), name)
		if err != nil || len(got) != 0 {
			t.Errorf("%q: %+v, %v", name, got, err)
		}
	}
	if n := len(log.all()); n != 0 {
		t.Errorf("%d requests sent", n)
	}
}

func TestAnUnreachableServerIsEmpty(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	endpoint := srv.URL + "/dns-query"
	srv.Close()
	got, err := newResolver(nil, endpoint).MX(context.Background(), "example.org")
	if err != nil || len(got) != 0 {
		t.Fatalf("MX = %+v, %v", got, err)
	}
}

func TestAnEndedContextIsItsError(t *testing.T) {
	_, endpoint := serve(t, 200, text(`{"Status":0,"Answer":[{"type":33,"data":"0 0 993 mail.example.org."}]}`))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := newResolver(nil, endpoint).SRV(ctx, "_imaps._tcp.example.org"); err == nil {
		t.Fatal("no error for an ended context")
	}
}

func TestCloudflareIsAskedOverHTTPS(t *testing.T) {
	r, ok := Cloudflare(nil).(*resolver)
	if !ok {
		t.Fatal("not the JSON resolver")
	}
	u, err := url.Parse(r.endpoint)
	if err != nil || u.Scheme != "https" || u.Host != "cloudflare-dns.com" || u.Path != "/dns-query" {
		t.Fatalf("endpoint %q", r.endpoint)
	}
}

func TestTheAnswerIsReadForSRVRecordsOnly(t *testing.T) {
	json := []byte(`{"Status":0,"Answer":[
	  {"name":"_imaps._tcp.example.org","type":33,"TTL":300,"data":"10 5 993 mail.example.org."},
	  {"name":"_imaps._tcp.example.org","type":5,"TTL":300,"data":"other.example.org."},
	  {"name":"_imaps._tcp.example.org","type":33,"TTL":300,"data":"x y z"},
	  {"name":"_imaps._tcp.example.org","type":33,"TTL":300,"data":"1 1 99999 big.example.org."}
	]}`)
	records := parseSRV(json)
	if len(records) != 1 || records[0] != (SRV{Target: "mail.example.org.", Port: 993, Priority: 10}) {
		t.Fatalf("records = %+v", records)
	}
	if got := parseSRV([]byte("not json")); len(got) != 0 {
		t.Errorf("not json: %+v", got)
	}
	if got := parseSRV([]byte(`{"Status":2}`)); len(got) != 0 {
		t.Errorf("SERVFAIL: %+v", got)
	}
}

func TestTheAnswerIsReadForMailExchangersOnly(t *testing.T) {
	json := []byte(`{"Status":0,"Answer":[
	  {"name":"example.org","type":15,"TTL":300,"data":"10 Mail.Example.org."},
	  {"name":"example.org","type":5,"TTL":300,"data":"other.example.org."},
	  {"name":"example.org","type":15,"TTL":300,"data":"x"},
	  {"name":"example.org","type":15,"TTL":300,"data":"20 a b"},
	  {"name":"example.org","type":15,"TTL":300,"data":"0 ."}
	]}`)
	got := parseMX(json)
	if len(got) != 1 || got[0] != (MX{Host: "mail.example.org", Preference: 10}) {
		t.Fatalf("MX = %+v", got)
	}
	if got := parseMX([]byte("not json")); len(got) != 0 {
		t.Errorf("not json: %+v", got)
	}
	if got := parseMX([]byte(`{"Status":2}`)); len(got) != 0 {
		t.Errorf("SERVFAIL: %+v", got)
	}
}

func TestAnAnswerOfManyRecordsIsBounded(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"Status":0,"Answer":[`)
	for i := range 100 {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"type":33,"data":"0 0 993 mail.example.org."}`)
	}
	b.WriteString(`]}`)
	if got := parseSRV([]byte(b.String())); len(got) != maxRecords {
		t.Fatalf("%d records", len(got))
	}
}

func TestHostNames(t *testing.T) {
	for name, want := range map[string]bool{
		"example.org": true, "_imaps._tcp.example.org": false, "a-b.example": true, "-a.example": false,
		"a-.example": false, "a..example": false, "": false, "exa mple.org": false, "b.example\r\nX": false,
		strings.Repeat("a", 64) + ".example": false, strings.Repeat("a.", 127) + "ab": false, "127.0.0.1": true,
		"bücher.example": false,
	} {
		if got := IsHostName(name, false); got != want {
			t.Errorf("IsHostName(%q) = %v", name, got)
		}
	}
	if !IsHostName("_imaps._tcp.example.org", true) {
		t.Error("a service label with underscores is refused")
	}
}

func TestACNAMEIsFoundWhenTheAnswerHasOne(t *testing.T) {
	log, endpoint := serve(t, 200, text(`{"Status":0,"Answer":[{"type":5,"data":"WKD.Keys.OpenPGP.org."},{"type":1,"data":"1.2.3.4"}]}`))
	name, found, err := newResolver(nil, endpoint).CNAME(context.Background(), "openpgpkey.example.org")
	if err != nil || !found || name != "wkd.keys.openpgp.org" {
		t.Errorf("name %q, found %v, err %v", name, found, err)
	}
	reqs := log.all()
	if len(reqs) != 1 || reqs[0].URL.Query().Get("type") != "CNAME" || reqs[0].URL.Query().Get("name") != "openpgpkey.example.org" {
		t.Errorf("requests = %v", reqs)
	}
}

// A host with addresses only, and one that does not exist, have no CNAME: not an error.
func TestAHostWithoutACNAMEIsNotFoundAndNotAnError(t *testing.T) {
	for _, body := range []string{
		`{"Status":0,"Answer":[{"type":1,"data":"1.2.3.4"}]}`, `{"Status":0}`, `{"Status":3}`,
		`{"Status":0,"Answer":[{"type":5,"data":"."}]}`,
	} {
		_, endpoint := serve(t, 200, text(body))
		name, found, err := newResolver(nil, endpoint).CNAME(context.Background(), "openpgpkey.example.org")
		if err != nil || found || name != "" {
			t.Errorf("%s: name %q, found %v, err %v", body, name, found, err)
		}
	}
}

// A lookup that failed is an error, so a caller can tell it from "none".
func TestACNAMELookupThatFailsIsAnError(t *testing.T) {
	for name, serveIt := range map[string]func() string{
		"server error": func() string { _, e := serve(t, 503, text("")); return e },
		"SERVFAIL":     func() string { _, e := serve(t, 200, text(`{"Status":2}`)); return e },
		"not JSON":     func() string { _, e := serve(t, 200, text(`<html>`)); return e },
		"oversized": func() string {
			_, e := serve(t, 200, text(`{"Status":0,"pad":"`+strings.Repeat("x", maxBytes)+`"}`))
			return e
		},
		"unreachable": func() string {
			srv := httptest.NewServer(http.NotFoundHandler())
			srv.Close()
			return srv.URL
		},
	} {
		if _, found, err := newResolver(nil, serveIt()).CNAME(context.Background(), "openpgpkey.example.org"); err == nil || found {
			t.Errorf("%s: found %v, err %v", name, found, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := newResolver(nil, "http://127.0.0.1:1/").CNAME(ctx, "openpgpkey.example.org"); err == nil {
		t.Error("an ended context is no answer")
	}
	if _, _, err := newResolver(nil, "http://127.0.0.1:1/").CNAME(context.Background(), "not a host"); err == nil {
		t.Error("a name that is not a host can't be looked up")
	}
}

// Records past the cap are not looked at.
func TestACNAMEPastTheRecordCapIsNotRead(t *testing.T) {
	var answers []string
	for range maxRecords {
		answers = append(answers, `{"type":1,"data":"1.2.3.4"}`)
	}
	answers = append(answers, `{"type":5,"data":"wkd.keys.openpgp.org."}`)
	_, endpoint := serve(t, 200, text(`{"Status":0,"Answer":[`+strings.Join(answers, ",")+`]}`))
	if _, found, err := newResolver(nil, endpoint).CNAME(context.Background(), "openpgpkey.example.org"); err != nil || found {
		t.Errorf("found %v, err %v", found, err)
	}
}

// parseDoHAnswerSeeds are FuzzParseDoHAnswer's seeds, run as unit cases by TestParseDoHAnswerSeeds.
func parseDoHAnswerSeeds(_ testing.TB, add func(data []byte)) {
	add([]byte(`{"Status":0,"Answer":[{"type":33,"data":"10 5 993 mail.example.org."}]}`))
	add([]byte(`{"Status":0,"Answer":[{"type":15,"data":"10 mail.example.org."}]}`))
	add([]byte(`{"Status":0,"Answer":[{"type":1e400,"data":null}]}`))
	add([]byte(`{"Status":"0","Answer":{}}`))
	add([]byte(`[]`))
}

func TestParseDoHAnswerSeeds(t *testing.T) {
	parseDoHAnswerSeeds(t, func(data []byte) { checkParseDoHAnswer(t, data) })
}

func checkParseDoHAnswer(t *testing.T, data []byte) {
	if n := len(parseSRV(data)); n > maxRecords {
		t.Fatalf("%d SRV records", n)
	}
	if n := len(parseMX(data)); n > maxRecords {
		t.Fatalf("%d MX records", n)
	}
}
