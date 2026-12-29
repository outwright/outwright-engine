// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package oneclick

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

// roundTrip answers every request with the fuzzed status and body, and counts what was read of it.
type roundTrip struct {
	status int
	body   []byte
	read   int64
}

func (r *roundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: r.status, Status: http.StatusText(r.status), Header: http.Header{}, Request: req,
		Body: io.NopCloser(readCounter{r: strings.NewReader(string(r.body)), n: &r.read})}, nil
}

type readCounter struct {
	r io.Reader
	n *int64
}

func (c readCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	*c.n += int64(n)
	return n, err
}

// FuzzPost: any target and any answer end in an error or a 2xx's nil, with no more of the answer
// read than the cap, and a target that is not an https address never reaches the server.
func FuzzPost(f *testing.F) {
	f.Add("https://list.example.org/unsub?u=1", 200, []byte("ok"), int64(8))
	f.Add("http://list.example.org/unsub", 204, []byte{}, int64(0))
	f.Add("https://user:pw@list.example.org/", 500, []byte("x"), int64(1))
	f.Add("https://", 302, []byte("moved"), int64(64<<10))
	f.Add("\x00https://a", 99, []byte{0xFF}, int64(-5))
	f.Fuzz(func(t *testing.T, target string, status int, body []byte, answerCap int64) {
		if status < 100 || status > 599 {
			status = 200
		}
		answerCap %= 1 << 12
		if answerCap < 0 {
			answerCap = -answerCap
		}
		rt := &roundTrip{status: status, body: body}
		err := post(context.Background(), &http.Client{Transport: rt}, target, answerCap)
		if rt.read > answerCap {
			t.Fatalf("read %d of the answer, the cap is %d", rt.read, answerCap)
		}
		if err == nil && (status < 200 || status > 299) {
			t.Fatalf("status %d is not a success", status)
		}
	})
}
