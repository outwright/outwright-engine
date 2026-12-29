// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package httpserver

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestTheHTTPFake is the fake HTTP server: a route answers with what it is given, and an answer it
// drops closes the connection.
func TestTheHTTPFake(t *testing.T) {
	var got Request
	s := Start(t, func(r Request) Response {
		got = r
		if r.Path == "/drop" {
			return Dropped
		}
		return JSON(201, `{"a":1}`)
	})

	if !t.Run("a route answers and the request is seen as sent", func(t *testing.T) {
		resp, err := http.Post(s.URL+"/x?y=1", "text/plain", strings.NewReader("body"))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 201 || string(body) != `{"a":1}` || resp.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("%d %q", resp.StatusCode, body)
		}
		if got.Method != "POST" || got.Path != "/x?y=1" || string(got.Body) != "body" || got.Header.Get("Content-Type") != "text/plain" {
			t.Fatalf("request %+v", got)
		}
	}) {
		return
	}

	t.Run("a dropped answer closes the connection", func(t *testing.T) {
		if resp, err := http.Get(s.URL + "/drop"); err == nil {
			resp.Body.Close()
			t.Fatalf("answered %d", resp.StatusCode)
		}
	})
}
