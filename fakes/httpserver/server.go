// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package httpserver is an in-process HTTP/1.1 server on 127.0.0.1 for tests, a port of
// Sources/OutwrightFakes/FakeHTTPServer: a route answers each request; bodies up to 1 MiB.
package httpserver

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// maxBody is the largest request body read.
const maxBody = 1 << 20

// Request is one request the server received: the target as sent (path and query).
type Request struct {
	Method, Path string
	Header       http.Header
	Body         []byte
}

// Response is what a route answers. A Status of 0 (Dropped) closes the connection without an
// answer, as when one is lost on the way.
type Response struct {
	Status int
	Body   []byte
	Header map[string]string
}

// Dropped closes the connection without answering.
var Dropped = Response{}

// JSON is an answer of JSON text.
func JSON(status int, text string) Response {
	return Response{Status: status, Body: []byte(text), Header: map[string]string{"Content-Type": "application/json"}}
}

// Server is a running fake HTTP server.
type Server struct {
	server *httptest.Server
	// URL is the server's base address, http://127.0.0.1:port.
	URL string
}

// Start starts a server answering with route for the length of the test.
func Start(t testing.TB, route func(Request) Response) *Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		if err != nil || len(body) > maxBody {
			drop(w)
			return
		}
		answer := route(Request{Method: r.Method, Path: r.RequestURI, Header: r.Header, Body: body})
		if answer.Status == 0 {
			drop(w)
			return
		}
		for name, value := range answer.Header {
			w.Header().Set(name, value)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(answer.Body)))
		w.Header().Set("Connection", "close")
		w.WriteHeader(answer.Status)
		_, _ = w.Write(answer.Body)
	}))
	t.Cleanup(s.Close)
	return &Server{server: s, URL: s.URL}
}

// Close stops the server; the test's end does it too.
func (s *Server) Close() { s.server.Close() }

func drop(w http.ResponseWriter) {
	if hj, ok := w.(http.Hijacker); ok {
		if conn, _, err := hj.Hijack(); err == nil {
			_ = conn.Close()
			return
		}
	}
	panic(http.ErrAbortHandler)
}
