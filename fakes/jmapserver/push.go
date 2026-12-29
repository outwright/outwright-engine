// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmapserver

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// maxSubscriptions is the most push subscriptions the server keeps.
const maxSubscriptions = 100

// pushTimeout is how long a post to a push URL may take.
const pushTimeout = 5 * time.Second

// PushSubscription is a push subscription as the server holds it.
type PushSubscription struct {
	ID, DeviceClientID, URL, Expires string
	Types                            []string
	Verified                         bool
	// P256DH and Auth are the keys a push is encrypted to (base64url), "" for none.
	P256DH, Auth string
	code         string
}

// stream is an open event source.
type stream struct {
	types  []string
	notify chan struct{}
}

type push struct {
	subs      map[string]*PushSubscription
	nextSub   int
	withhold  bool
	streams   map[*stream]bool
	streamsUp int
	// closeAtOnce ends each event source stream right after its 200 (CloseEventSourcesAtOnce).
	closeAtOnce bool
	// cutOpen cuts each event source's connection right after its 200 and a ping, inside an event
	// (CutEventSources).
	cutOpen bool
	// asPage answers each event source with an ordinary page (ServeEventSourcesAsPage).
	asPage bool
	// pingsAsked is the ping each event source asked for, in seconds (EventSourcePings).
	pingsAsked []int
}

func (p *push) init() {
	p.subs, p.streams = map[string]*PushSubscription{}, map[*stream]bool{}
}

// WithholdVerification stops (true) or resumes sending a new subscription's PushVerification.
func (s *Server) WithholdVerification(withhold bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.withhold = withhold
}

// PushSubscriptions is every push subscription by its id.
func (s *Server) PushSubscriptions() map[string]PushSubscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]PushSubscription{}
	for id, sub := range s.subs {
		c := *sub
		c.Types = slices.Clone(sub.Types)
		out[id] = c
	}
	return out
}

// DropPushSubscription forgets a push subscription, as a server that lost it.
func (s *Server) DropPushSubscription(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.subs, id)
}

// CloseEventSourcesAtOnce makes each event source stream end right after its 200, as a server or
// proxy that answers and closes at once.
func (s *Server) CloseEventSourcesAtOnce(close bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeAtOnce = close
}

// CutEventSources makes each event source's connection be cut right after its 200 and a ping, in
// the middle of an event, as a proxy that times a long answer out does.
func (s *Server) CutEventSources(cut bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cutOpen = cut
}

// ServeEventSourcesAsPage makes each event source be answered 200 with an ordinary page, as a
// captive portal or a wrong address does.
func (s *Server) ServeEventSourcesAsPage(page bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asPage = page
}

// EventSourcePings is the ping each event source opened asked for, in seconds, in order.
func (s *Server) EventSourcePings() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.pingsAsked)
}

// OpenEventSources is how many event source streams are open now.
func (s *Server) OpenEventSources() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streamsUp
}

// states is every type's state at one moment.
type states struct {
	email, mailbox, delivery uint64
}

func (s *Server) states() states {
	return states{email: s.emailLog.state, mailbox: s.boxLog.state, delivery: s.delivery}
}

// changed is the types whose state moved since before, by their state now.
func (s *Server) changed(before states) map[string]string {
	now := s.states()
	out := map[string]string{}
	if now.email != before.email {
		out["Email"] = strconv.FormatUint(now.email, 10)
	}
	if now.mailbox != before.mailbox {
		out["Mailbox"] = strconv.FormatUint(now.mailbox, 10)
	}
	if now.delivery != before.delivery {
		out["EmailDelivery"] = strconv.FormatUint(now.delivery, 10)
	}
	return out
}

// announce tells the event sources and the verified push subscriptions what changed since
// before. The server's lock is held.
func (s *Server) announce(before states) {
	changed := s.changed(before)
	if len(changed) == 0 {
		return
	}
	for st := range s.streams {
		select {
		case st.notify <- struct{}{}:
		default:
		}
	}
	for _, sub := range s.subs {
		if !sub.Verified {
			continue
		}
		types := map[string]string{}
		for k, v := range changed {
			if len(sub.Types) == 0 || slices.Contains(sub.Types, k) {
				types[k] = v
			}
		}
		if len(types) == 0 {
			continue
		}
		body, err := json.Marshal(map[string]any{"@type": "StateChange", "changed": map[string]any{AccountID: types}})
		if err != nil {
			continue
		}
		s.send(*sub, body)
	}
}

// send posts body to the subscription's URL on a goroutine of its own, encrypted to its keys
// when it has them.
func (s *Server) send(sub PushSubscription, body []byte) {
	s.wg.Go(func() {
		if sub.P256DH != "" && sub.Auth != "" {
			sealed, err := webPushEncrypt(sub.P256DH, sub.Auth, body)
			if err != nil {
				return
			}
			body = sealed
		}
		client := &http.Client{Timeout: pushTimeout}
		req, err := http.NewRequest("POST", sub.URL, bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		if sub.P256DH != "" {
			req.Header.Set("Content-Encoding", "aes128gcm")
		}
		req.Header.Set("TTL", "86400")
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
	})
}

// pushMethod runs PushSubscription/get or /set (RFC 8620 §7.2).
func (s *Server) pushMethod(req *request, name string, args map[string]json.RawMessage) (string, map[string]any, *methodError) {
	switch name {
	case "PushSubscription/get":
		var a struct {
			IDs *[]string `json:"ids"`
		}
		if err := decode(args, &a); err != nil {
			return "", nil, err
		}
		list, notFound := []any{}, []string{}
		ids := sortedKeys(s.subs)
		if a.IDs != nil {
			ids = *a.IDs
		}
		for _, id := range ids {
			sub, ok := s.subs[id]
			if !ok {
				notFound = append(notFound, id)
				continue
			}
			list = append(list, map[string]any{"id": id, "deviceClientId": sub.DeviceClientID, "expires": nullable(sub.Expires),
				"types": sub.Types})
		}
		return "", map[string]any{"list": list, "notFound": notFound}, nil
	case "PushSubscription/set":
		return "", s.pushSet(req, args), nil
	}
	return "", nil, errorOf("unknownMethod")
}

func (s *Server) pushSet(req *request, args map[string]json.RawMessage) map[string]any {
	var a struct {
		Create map[string]struct {
			DeviceClientID string            `json:"deviceClientId"`
			URL            string            `json:"url"`
			Keys           map[string]string `json:"keys"`
			Expires        string            `json:"expires"`
			Types          []string          `json:"types"`
		} `json:"create"`
		Update  map[string]map[string]json.RawMessage `json:"update"`
		Destroy []string                              `json:"destroy"`
	}
	result := map[string]any{}
	if decode(args, &a) != nil {
		return map[string]any{"notCreated": map[string]any{}, "notUpdated": map[string]any{}}
	}
	if a.Create != nil {
		made, not := map[string]any{}, map[string]any{}
		for _, cid := range sortedKeys(a.Create) {
			c := a.Create[cid]
			if !strings.HasPrefix(c.URL, "https://") && !strings.HasPrefix(c.URL, "http://") || len(s.subs) >= maxSubscriptions {
				not[cid] = setError("invalidProperties", "url")
				continue
			}
			s.nextSub++
			id := fmt.Sprintf("ps%d", s.nextSub)
			sub := &PushSubscription{ID: id, DeviceClientID: c.DeviceClientID, URL: c.URL, Expires: c.Expires,
				Types: c.Types, P256DH: c.Keys["p256dh"], Auth: c.Keys["auth"], code: "code-" + id}
			s.subs[id] = sub
			req.created[cid] = id
			made[cid] = map[string]string{"id": id}
			if !s.withhold {
				body, err := json.Marshal(map[string]string{"@type": "PushVerification", "pushSubscriptionId": id,
					"verificationCode": sub.code})
				if err == nil {
					s.send(*sub, body)
				}
			}
		}
		result["created"], result["notCreated"] = made, not
	}
	if a.Update != nil {
		done, not := map[string]any{}, map[string]any{}
		for _, raw := range sortedKeys(a.Update) {
			id := req.resolve(raw)
			sub, ok := s.subs[id]
			if !ok {
				not[raw] = setError("notFound", "")
				continue
			}
			next := *sub
			bad := ""
			for _, k := range sortedKeys(a.Update[raw]) {
				v := a.Update[raw][k]
				switch k {
				case "verificationCode":
					var code string
					if json.Unmarshal(v, &code) != nil || code != sub.code {
						bad = k
					}
					next.Verified = true
				case "expires":
					if json.Unmarshal(v, &next.Expires) != nil {
						bad = k
					}
				case "types":
					if json.Unmarshal(v, &next.Types) != nil {
						bad = k
					}
				default:
					bad = k
				}
			}
			if bad != "" {
				not[raw] = setError("invalidProperties", bad)
				continue
			}
			*sub = next
			done[id] = nil
		}
		result["updated"], result["notUpdated"] = done, not
	}
	if a.Destroy != nil {
		gone, not := []string{}, map[string]any{}
		for _, raw := range a.Destroy {
			id := req.resolve(raw)
			if _, ok := s.subs[id]; !ok {
				not[raw] = setError("notFound", "")
				continue
			}
			delete(s.subs, id)
			gone = append(gone, id)
		}
		result["destroyed"], result["notDestroyed"] = gone, not
	}
	return result
}

// maxPing is the longest ping interval taken, in seconds.
const maxPing = 3600

// eventSource serves the event source (RFC 8620 §7.3): a state event whenever a type it asked
// for changes, pings at the interval asked for, and an end after the first state event when
// closeafter is state.
func (s *Server) eventSource(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	types := []string{}
	if t := q.Get("types"); t != "" && t != "*" {
		for _, one := range strings.Split(t, ",") {
			if one = strings.TrimSpace(one); one != "" && len(types) < 16 {
				types = append(types, one)
			}
		}
	}
	closeAfter := q.Get("closeafter") == "state"
	ping, err := strconv.Atoi(q.Get("ping"))
	if err != nil || ping < 0 {
		ping = 0
	}
	ping = min(ping, maxPing)
	s.mu.Lock()
	s.pingsAsked = append(s.pingsAsked, ping)
	s.mu.Unlock()
	flusher, ok := w.(http.Flusher)
	if r.Method != "GET" || !ok {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	page := s.asPage
	s.mu.Unlock()
	if page {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, "<html><body>Sign in to the network</body></html>")
		return
	}
	st := &stream{types: types, notify: make(chan struct{}, 1)}
	s.mu.Lock()
	last := s.stateMap(types)
	s.streams[st] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.streams, st)
		s.streamsUp--
		s.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	s.mu.Lock()
	s.streamsUp++
	atOnce, cut := s.closeAtOnce, s.cutOpen
	s.mu.Unlock()
	if atOnce {
		return
	}
	if cut {
		_, _ = fmt.Fprint(w, "event: ping\ndata: {}\n\nevent: state\ndata: {")
		flusher.Flush()
		panic(http.ErrAbortHandler)
	}
	var tick <-chan time.Time
	if ping > 0 {
		ticker := time.NewTicker(time.Duration(ping) * time.Second)
		defer ticker.Stop()
		tick = ticker.C
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.done:
			return
		case <-tick:
			if _, err := fmt.Fprintf(w, "event: ping\ndata: {\"@type\":\"Ping\",\"interval\":%d}\n\n", ping); err != nil {
				return
			}
			flusher.Flush()
		case <-st.notify:
			s.mu.Lock()
			now := s.stateMap(types)
			s.mu.Unlock()
			if mapsEqual(now, last) {
				continue
			}
			last = now
			data, err := json.Marshal(map[string]any{"@type": "StateChange", "changed": map[string]any{AccountID: now}})
			if err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "event: state\ndata: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
			if closeAfter {
				return
			}
		}
	}
}

// stateMap is the states of the types asked for (all for none).
func (s *Server) stateMap(types []string) map[string]string {
	now := s.states()
	all := map[string]string{"Email": strconv.FormatUint(now.email, 10), "Mailbox": strconv.FormatUint(now.mailbox, 10),
		"EmailDelivery": strconv.FormatUint(now.delivery, 10)}
	if len(types) == 0 {
		return all
	}
	out := map[string]string{}
	for _, t := range types {
		if v, ok := all[t]; ok {
			out[t] = v
		}
	}
	return out
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// webPushEncrypt is a mail server's aes128gcm Web Push encryption (RFC 8291, RFC 8188) of plain to
// the receiver's keys (base64url, as the subscription carries them), in one record.
func webPushEncrypt(p256dh, auth string, plain []byte) ([]byte, error) {
	receiverBytes, err := base64.RawURLEncoding.DecodeString(p256dh)
	if err != nil {
		return nil, err
	}
	secret, err := base64.RawURLEncoding.DecodeString(auth)
	if err != nil {
		return nil, err
	}
	receiver, err := ecdh.P256().NewPublicKey(receiverBytes)
	if err != nil {
		return nil, err
	}
	sender, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	shared, err := sender.ECDH(receiver)
	if err != nil {
		return nil, err
	}
	senderBytes := sender.PublicKey().Bytes()
	info := append(append([]byte("WebPush: info\x00"), receiverBytes...), senderBytes...)
	ikm, err := hkdf.Key(sha256.New, shared, secret, string(info), 32)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, err
	}
	expandOne := func(label string, n int) []byte {
		m := hmac.New(sha256.New, prk)
		m.Write([]byte(label))
		m.Write([]byte{1})
		return m.Sum(nil)[:n]
	}
	block, err := aes.NewCipher(expandOne("Content-Encoding: aes128gcm\x00", 16))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nil, expandOne("Content-Encoding: nonce\x00", 12), append(plain, 2), nil)
	header := make([]byte, 21)
	copy(header, salt)
	binary.BigEndian.PutUint32(header[16:20], 4096)
	header[20] = byte(len(senderBytes))
	return append(append(header, senderBytes...), sealed...), nil
}
