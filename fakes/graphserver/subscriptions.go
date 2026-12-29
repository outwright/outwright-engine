// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graphserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The change-notification half (/subscriptions), as Graph behaves: a create first posts
// ?validationToken= to the notification and lifecycle URLs and is 400 unless both echo it; a
// second subscription on the same resource and change type is 409; the expiry is at most 10,080
// minutes away.

// maxLifetime is Graph's cap on a mail subscription's life.
const maxLifetime = 10_080 * time.Minute

// Subscription is a change-notification subscription as the fake holds it.
type Subscription struct {
	ID, Resource, ChangeType, NotificationURL string
	Expires                                   time.Time
}

type heldSubscription struct {
	Subscription
	lifecycleURL, clientState string
}

type subscriptions struct {
	held       []heldSubscription
	subCounter int
	refuseWith int
	hidden     int
}

// Subscriptions is the subscriptions held, oldest first.
func (s *Server) Subscriptions() []Subscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Subscription, 0, len(s.held))
	for _, h := range s.held {
		out = append(out, h.Subscription)
	}
	return out
}

// RefuseSubscriptions makes creates answer status from now on (0: normal service), as Graph does
// without consent.
func (s *Server) RefuseSubscriptions(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuseWith = status
}

// HideFromNextListing makes the next listing answer empty, as when another device's create lands
// right after it.
func (s *Server) HideFromNextListing() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hidden++
}

// DropSubscriptions forgets every subscription, as when Microsoft removes them or they lapse.
func (s *Server) DropSubscriptions() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held = nil
}

// DeliverNewMail posts a change notification for a new message to every subscription's URL.
func (s *Server) DeliverNewMail() {
	s.mu.Lock()
	held := slices.Clone(s.held)
	s.mu.Unlock()
	for _, h := range held {
		body, _ := json.Marshal(map[string]any{"value": []map[string]any{{
			"subscriptionId": h.ID, "clientState": h.clientState, "changeType": "created",
			"resource": "Users/00000000-0000-0000-0000-000000000001/Messages/AAMk", "tenantId": "00000000-0000-0000-0000-000000000002",
		}}})
		_, _, _ = post(h.NotificationURL, body, "application/json")
	}
}

// DeliverNewMailIn posts a change notification for a new message in the folder of id to the
// subscriptions on that folder's messages alone (me/mailFolders('<id>')/messages).
func (s *Server) DeliverNewMailIn(id string) {
	s.mu.Lock()
	held := slices.Clone(s.held)
	s.mu.Unlock()
	for _, h := range held {
		if folder, ok := subscribedFolder(h.Resource); !ok || !strings.EqualFold(folder, id) {
			continue
		}
		body, _ := json.Marshal(map[string]any{"value": []map[string]any{{
			"subscriptionId": h.ID, "clientState": h.clientState, "changeType": "created",
			"resource": "Users/00000000-0000-0000-0000-000000000001/Messages/AAMk", "tenantId": "00000000-0000-0000-0000-000000000002",
		}}})
		_, _, _ = post(h.NotificationURL, body, "application/json")
	}
}

// subscribedFolder is the folder id of a resource me/mailFolders('<id>')/messages.
func subscribedFolder(resource string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.ToLower(resource), "me/mailfolders('")
	if !ok {
		return "", false
	}
	end := strings.Index(rest, "')/messages")
	if end < 0 || rest[end:] != "')/messages" {
		return "", false
	}
	return resource[len("me/mailFolders('") : len("me/mailFolders('")+end], true
}

// noSuchFolder is whether resource names the messages of a folder the server does not hold, by
// an id that is no well-known name: Graph answers 404.
func (s *Server) noSuchFolder(resource string) bool {
	id, ok := subscribedFolder(resource)
	if !ok || strings.EqualFold(id, "inbox") {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.mailFolders {
		if f.id == id || f.WellKnown != "" && strings.EqualFold(f.WellKnown, id) {
			return false
		}
	}
	return true
}

// isSubscriptionPath is whether path (without its query) is a subscription route.
func isSubscriptionPath(path string) bool {
	return path == "/v1.0/subscriptions" || strings.HasPrefix(path, "/v1.0/subscriptions/")
}

// subscriptionRoute serves /subscriptions without the server's lock held, taking it itself: a
// create's validation posts out, and the target may be slow.
func (s *Server) subscriptionRoute(r Request, path string, query map[string]string) response {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(path, "/v1.0/"), "/"), "/")
	switch {
	case r.Method == http.MethodPost && len(parts) == 1:
		return s.createSubscription(r)
	case r.Method == http.MethodGet && len(parts) == 1:
		return s.listSubscriptions(query)
	case r.Method == http.MethodPatch && len(parts) == 2:
		return s.renewSubscription(parts[1], r)
	case r.Method == http.MethodDelete && len(parts) == 2:
		s.mu.Lock()
		defer s.mu.Unlock()
		i := slices.IndexFunc(s.held, func(h heldSubscription) bool { return h.ID == parts[1] })
		if i < 0 {
			return status(404)
		}
		s.held = slices.Delete(s.held, i, i+1)
		return status(204)
	}
	return status(404)
}

func (s *Server) createSubscription(r Request) response {
	s.mu.Lock()
	refuse := s.refuseWith
	s.mu.Unlock()
	if refuse != 0 {
		return status(refuse)
	}
	var in map[string]any
	if json.Unmarshal(r.Body, &in) != nil {
		return status(400)
	}
	str := func(k string) string { v, _ := in[k].(string); return v }
	resource, changeType, target, lifecycle, state := str("resource"), str("changeType"), str("notificationUrl"),
		str("lifecycleNotificationUrl"), str("clientState")
	expires, err := time.Parse(time.RFC3339Nano, str("expirationDateTime"))
	if resource == "" || changeType == "" || target == "" || lifecycle == "" || len(state) > 128 || err != nil ||
		!expires.After(time.Now()) || time.Until(expires) > maxLifetime {
		return status(400)
	}
	if s.noSuchFolder(resource) {
		return status(404)
	}
	if s.isTaken(resource, changeType) {
		return status(409)
	}
	token := fmt.Sprintf("Validation: Testing client application reachability for subscription Request-Id: %d", time.Now().UnixNano())
	for _, u := range []string{target, lifecycle} {
		if !validates(u, token) {
			return status(400)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Another create may have won while this one validated.
	if s.isTakenLocked(resource, changeType) {
		return status(409)
	}
	s.subCounter++
	made := Subscription{ID: fmt.Sprintf("sub-%d", s.subCounter), Resource: resource, ChangeType: changeType,
		NotificationURL: target, Expires: expires}
	s.held = append(s.held, heldSubscription{Subscription: made, lifecycleURL: lifecycle, clientState: state})
	return ok(subscriptionObject(made), 201)
}

func (s *Server) isTaken(resource, changeType string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isTakenLocked(resource, changeType)
}

func (s *Server) isTakenLocked(resource, changeType string) bool {
	return slices.ContainsFunc(s.held, func(h heldSubscription) bool {
		return h.Resource == resource && h.ChangeType == changeType
	})
}

func (s *Server) listSubscriptions(query map[string]string) response {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hidden > 0 {
		s.hidden--
		return ok(map[string]any{"value": []any{}}, 200)
	}
	skip, _ := strconv.Atoi(query["$skip"])
	skip = min(max(skip, 0), len(s.held))
	page := s.held[skip:min(skip+s.pageSize, len(s.held))]
	list := []map[string]any{}
	for _, h := range page {
		list = append(list, subscriptionObject(h.Subscription))
	}
	body := map[string]any{"value": list}
	if skip+len(page) < len(s.held) {
		body["@odata.nextLink"] = fmt.Sprintf("http://127.0.0.1:%s/v1.0/subscriptions?$skip=%d", s.port, skip+s.pageSize)
	}
	return ok(body, 200)
}

func (s *Server) renewSubscription(id string, r Request) response {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.held, func(h heldSubscription) bool { return h.ID == id })
	if i < 0 {
		return status(404)
	}
	var in struct {
		Expires string `json:"expirationDateTime"`
	}
	if json.Unmarshal(r.Body, &in) != nil {
		return status(400)
	}
	expires, err := time.Parse(time.RFC3339Nano, in.Expires)
	if err != nil || !expires.After(time.Now()) || time.Until(expires) > maxLifetime {
		return status(400)
	}
	s.held[i].Expires = expires
	return ok(subscriptionObject(s.held[i].Subscription), 200)
}

// subscriptionObject is a subscription in Graph's JSON, its expiry with seven fractional digits.
func subscriptionObject(m Subscription) map[string]any {
	return map[string]any{"id": m.ID, "resource": m.Resource, "changeType": m.ChangeType,
		"notificationUrl": m.NotificationURL, "expirationDateTime": m.Expires.UTC().Format("2006-01-02T15:04:05.0000000Z"),
		"applicationId": "00000000-0000-0000-0000-000000000003"}
}

// validates is whether target echoes the validation token.
func validates(target, token string) bool {
	u, err := url.Parse(target)
	if err != nil {
		return false
	}
	q := u.Query()
	q.Set("validationToken", token)
	u.RawQuery = q.Encode()
	code, body, err := post(u.String(), nil, "text/plain")
	return err == nil && code == 200 && string(body) == token
}

func post(target string, body []byte, contentType string) (int, []byte, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(target, contentType, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	return resp.StatusCode, data, err
}
