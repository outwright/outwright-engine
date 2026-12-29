// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
)

// The event source (RFC 8620 §7.3): a text/event-stream the server writes a state event to
// whenever a type of the account changes, the counterpart of IMAP's IDLE. The stream is read as
// hostile: its lines and events are capped, and what does not read is passed over.

const (
	// maxEventLine is the longest line of the stream read; maxEventData the most data one event
	// gathers. Past either the stream is dropped.
	maxEventLine = 64 << 10
	maxEventData = 256 << 10
	// eventSlack is how much longer than the ping interval a quiet stream is waited on before it
	// is taken as broken.
	eventSlack = 30 * time.Second
)

// eventHeadersWait bounds the wait for the stream's answer (its status and headers): a server that
// takes the request and never answers is a broken stream, as one gone quiet is. As long as an API
// request is given (timeout): opening a stream asks no more work of the server than a request.
var eventHeadersWait = timeout

// eventHeadersTimer runs f once d has passed, unless the stop it gives is called first (true
// then): time.AfterFunc. A test sets it to run the bound out by hand.
var eventHeadersTimer = func(d time.Duration, f func()) (stop func() bool) { return time.AfterFunc(d, f).Stop }

// errEventTooLong is a line or an event over its cap.
var errEventTooLong = errors.New("jmap: event too long")

// Watch reads the event source for the types (e.g. "Email", "Mailbox") with a ping every ping:
// opened is called once the stream is up, heard (when given) on every line it sends after, pings
// included, each with the account's changed states (type to state) on every state event of the
// mail account. It returns when ctx ends (ErrCancelled), or the
// stream ends or breaks: a stream quiet for longer than ping and eventSlack is broken.
func (c *Client) Watch(ctx context.Context, types []string, ping time.Duration, opened, heard func(), each func(map[string]string)) error {
	pingSeconds := max(int(ping/time.Second), 1)
	target := expand(c.session.EventSourceURL, map[string]string{"types": strings.Join(types, ","),
		"closeafter": "no", "ping": strconv.Itoa(pingSeconds)})
	if target == "" {
		return ErrNotFound
	}
	// The template's comma between types is percent-encoded by expand; RFC 8620 §7.3 lists them
	// joined by commas, which the server reads either way.
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(watchCtx, "GET", target, nil)
	if err != nil {
		return ErrMalformed
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", c.authorization)
	h := *c.http
	h.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("jmap: redirect refused") }
	stopAnswered := eventHeadersTimer(eventHeadersWait, cancel)
	resp, err := h.Do(req)
	if !stopAnswered() && err == nil {
		// The bound passed as the answer came: the stream is cancelled already.
		_ = resp.Body.Close()
		err = context.DeadlineExceeded
	}
	if err != nil {
		if ctx.Err() != nil {
			return ErrCancelled
		}
		if errors.Is(err, httpx.ErrNotSent) {
			return &HTTPError{Status: http.StatusTooManyRequests}
		}
		return transportErr(err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case 200:
	case 401, 403:
		return ErrAuth
	default:
		return httpError(resp)
	}
	// A 200 that is no event stream (a captive portal's page, a wrong address) never opened.
	if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType != "text/event-stream" {
		return ErrMalformed
	}
	quiet := time.Duration(pingSeconds)*time.Second + eventSlack
	timer := time.AfterFunc(quiet, cancel)
	defer timer.Stop()
	if opened != nil {
		opened()
	}
	account := c.session.MailAccount
	err = readEvents(resp.Body, func() {
		timer.Reset(quiet)
		if heard != nil {
			heard()
		}
	}, func(event, data string) {
		if event != "state" {
			return
		}
		if changed, ok := readStateChange([]byte(data))[account]; ok {
			each(changed)
		}
	})
	if ctx.Err() != nil {
		return ErrCancelled
	}
	if errors.Is(err, errEventTooLong) {
		return err
	}
	// Its end, a cut connection (a proxy timing the long answer out) or a stream gone quiet: the
	// connection broke, whatever the read said.
	return ErrTransport
}

// readEvents reads a text/event-stream (the HTML Living Standard's "server-sent events"): each
// line read tells alive, each event its type ("message" when it names none) and data. It ends
// with the stream's error (io.EOF at its end), or errEventTooLong.
func readEvents(r io.Reader, alive func(), dispatch func(event, data string)) error {
	br := bufio.NewReaderSize(r, 4096)
	var event string
	var data bytes.Buffer
	hasData := false
	for {
		line, err := readLine(br)
		if err != nil {
			return err
		}
		if alive != nil {
			alive()
		}
		if len(line) == 0 {
			if hasData {
				name := event
				if name == "" {
					name = "message"
				}
				dispatch(name, strings.TrimSuffix(data.String(), "\n"))
			}
			event, hasData = "", false
			data.Reset()
			continue
		}
		if line[0] == ':' {
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			event = string(value)
		case "data":
			if data.Len()+len(value)+1 > maxEventData {
				return errEventTooLong
			}
			data.Write(value)
			data.WriteByte('\n')
			hasData = true
		}
	}
}

// readLine is the stream's next line without its end (CRLF, LF or CR), at most maxEventLine.
func readLine(br *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		b, err := br.ReadByte()
		if err != nil {
			return nil, err
		}
		switch b {
		case '\n':
			return line, nil
		case '\r':
			if next, err := br.Peek(1); err == nil && next[0] == '\n' {
				_, _ = br.ReadByte()
			}
			return line, nil
		}
		if len(line) == maxEventLine {
			return nil, errEventTooLong
		}
		line = append(line, b)
	}
}

// maxChangedAccounts and maxChangedTypes bound what one state event is read for.
const (
	maxChangedAccounts = 64
	maxChangedTypes    = 64
)

// readStateChange is a StateChange's changed states by account, then type (RFC 8620 §7.1);
// nothing for anything else.
func readStateChange(data []byte) map[string]map[string]string {
	var v struct {
		Type    string                     `json:"@type"`
		Changed map[string]json.RawMessage `json:"changed"`
	}
	out := map[string]map[string]string{}
	if json.Unmarshal(data, &v) != nil || v.Type != "StateChange" {
		return out
	}
	for account, raw := range v.Changed {
		if len(out) == maxChangedAccounts || !validID(account) {
			continue
		}
		var states map[string]string
		if json.Unmarshal(raw, &states) != nil {
			continue
		}
		kept := map[string]string{}
		for typ, state := range states {
			if len(kept) < maxChangedTypes && clip(typ, 255) != "" && clip(state, maxString) != "" {
				kept[typ] = state
			}
		}
		out[account] = kept
	}
	return out
}
