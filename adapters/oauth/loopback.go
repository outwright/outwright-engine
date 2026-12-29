// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultLoopbackTimeout is how long a sign-in waits for the browser to come back.
const DefaultLoopbackTimeout = 5 * time.Minute

// LoopbackOptions shape a loopback redirect.
type LoopbackOptions struct {
	// Host is the name in the redirect URI: "127.0.0.1" (the default) or "localhost", as the
	// provider's registration names its loopback redirect. The listener is on 127.0.0.1 either way.
	Host string
	// Timeout is how long the wait lasts; zero is DefaultLoopbackTimeout.
	Timeout time.Duration
	Issuer  IssuerCheck
	// RunOut, once closed, ends the wait as if Timeout had passed; nil waits the real time. Only
	// tests set it, to run the wait out by hand.
	RunOut <-chan struct{}
}

// The pages the browser is shown when it comes back.
const (
	donePage   = "<!doctype html><meta charset=utf-8><title>Signed in</title><p>The sign-in is done. You may close this window."
	failedPage = "<!doctype html><meta charset=utf-8><title>Not signed in</title><p>The sign-in did not finish. You may close this window and try again."
)

// Loopback listens for one sign-in's redirect (RFC 8252 section 7.3) on 127.0.0.1, on a port the
// system chooses. redirect is the URI to register the request with; wait is the code the browser
// brings back with the right state. Exactly one redirect with the right state is taken: an error
// or no code in it ends the sign-in as much as a code does. One with another state is answered
// 400 and the wait goes on. The listener closes after the one taken, when wait's context or ctx
// ends, or when the timeout passes.
func Loopback(ctx context.Context, state string, o LoopbackOptions) (redirect string, wait func(context.Context) (string, error), err error) {
	host := o.Host
	if host == "" {
		host = "127.0.0.1"
	}
	if host != "127.0.0.1" && !strings.EqualFold(host, "localhost") {
		return "", nil, fail(KindMalformed)
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = DefaultLoopbackTimeout
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, &Error{Kind: KindTransport, Err: err}
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return "", nil, fail(KindTransport)
	}
	port := addr.Port
	type result struct {
		code string
		err  error
	}
	answered := make(chan result, 1)
	var once sync.Once
	srv := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    64 << 10,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Connection", "close")
			if r.Method != http.MethodGet || r.URL.Path != "/" {
				http.NotFound(w, r)
				return
			}
			code, err := IssuedCode(r.URL.Query(), state, o.Issuer)
			if errors.Is(err, ErrWrongState) {
				// Not this sign-in's answer: refused, and the wait goes on for the right one.
				http.Error(w, "not this sign-in", http.StatusBadRequest)
				return
			}
			taken := false
			once.Do(func() {
				taken = true
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(failedPage))
				} else {
					_, _ = w.Write([]byte(donePage))
				}
				answered <- result{code, err}
			})
			if !taken {
				http.Error(w, "gone", http.StatusGone)
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	var closing sync.Once
	shut := func() {
		closing.Do(func() {
			// The page is written before the answer is handed on; Shutdown lets it finish.
			sctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if srv.Shutdown(sctx) != nil {
				_ = srv.Close()
			}
		})
	}
	stop := context.AfterFunc(ctx, shut)
	redirect = "http://" + host + ":" + strconv.Itoa(port) + "/"
	wait = func(wctx context.Context) (string, error) {
		defer stop()
		defer shut()
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case r := <-answered:
			return r.code, r.err
		case <-timer.C:
			return "", fail(KindTimedOut)
		case <-o.RunOut:
			return "", fail(KindTimedOut)
		case <-wctx.Done():
			return "", &Error{Kind: KindCancelled, Err: wctx.Err()}
		case <-ctx.Done():
			return "", &Error{Kind: KindCancelled, Err: ctx.Err()}
		}
	}
	return redirect, wait, nil
}
