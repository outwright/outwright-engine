// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package httpserver

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// Test support tests: the route sees the request, and its answer or a dropped connection comes back.

func TestARouteAnswers(t *testing.T) {
	var got Request
	s := Start(t, func(r Request) Response {
		got = r
		return JSON(201, `{"a":1}`)
	})
	resp, err := http.Post(s.URL+"/x?y=1", "text/plain", strings.NewReader("body"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 201 || string(body) != `{"a":1}` || resp.Header.Get("Content-Type") != "application/json" {
		t.Errorf("%d %q", resp.StatusCode, body)
	}
	if got.Method != "POST" || got.Path != "/x?y=1" || string(got.Body) != "body" || got.Header.Get("Content-Type") != "text/plain" {
		t.Errorf("request %+v", got)
	}
}

func TestADroppedAnswerClosesTheConnection(t *testing.T) {
	s := Start(t, func(Request) Response { return Dropped })
	if resp, err := http.Get(s.URL + "/"); err == nil {
		resp.Body.Close()
		t.Errorf("answered %d", resp.StatusCode)
	}
}
