// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// Change-notification subscriptions (/subscriptions).

const (
	// maxClientState is Graph's cap on clientState.
	maxClientState = 128
	// maxSubscriptionField is the longest field of a subscription read.
	maxSubscriptionField = 2048
)

// Subscription is a change-notification subscription as Graph reports it.
type Subscription struct {
	ID, Resource, ChangeType, NotificationURL string
	Expires                                   time.Time
}

// SubscriptionRequest is what a new subscription watches and where Graph posts.
type SubscriptionRequest struct {
	Resource, ChangeType, NotificationURL, LifecycleURL string
	// ClientState is echoed in every notification; at most 128 characters.
	ClientState string
}

// CreateSubscription subscribes r.Resource for r.ChangeType until expires. Graph first posts a
// validation token to the notification and lifecycle URLs, which must echo it; a subscription of
// this app on the same resource and change type already there is KindConflict. URLs that are not
// https (or plain http to loopback) are KindMalformed, nothing sent.
func (c *Client) CreateSubscription(ctx context.Context, r SubscriptionRequest, expires time.Time) (Subscription, error) {
	if !isReachable(r.NotificationURL) || !isReachable(r.LifecycleURL) || len(r.ClientState) > maxClientState {
		return Subscription{}, fail(KindMalformed)
	}
	body, err := json.Marshal(map[string]string{
		"changeType": r.ChangeType, "notificationUrl": r.NotificationURL, "lifecycleNotificationUrl": r.LifecycleURL,
		"resource": r.Resource, "expirationDateTime": graphTime(expires), "clientState": r.ClientState,
	})
	if err != nil {
		return Subscription{}, fail(KindMalformed)
	}
	u, err := c.url("subscriptions")
	if err != nil {
		return Subscription{}, err
	}
	data, err := c.send(ctx, http.MethodPost, u, request{body: body})
	if err != nil {
		return Subscription{}, err
	}
	return subscriptionOf(data)
}

// Subscriptions is every subscription this app holds for the signed-in user.
func (c *Client) Subscriptions(ctx context.Context) ([]Subscription, error) {
	u, err := c.url("subscriptions")
	if err != nil {
		return nil, err
	}
	pages, err := c.pages(ctx, u, "")
	if err != nil {
		return nil, err
	}
	var found []Subscription
	for _, p := range pages {
		list, err := subscriptionPage(p)
		if err != nil {
			return nil, err
		}
		found = append(found, list...)
	}
	return found, nil
}

// RenewSubscription moves a subscription's expiry; the expiry Graph set comes back. KindNotFound
// when it is gone.
func (c *Client) RenewSubscription(ctx context.Context, id string, expires time.Time) (time.Time, error) {
	body, err := json.Marshal(map[string]string{"expirationDateTime": graphTime(expires)})
	if err != nil {
		return time.Time{}, fail(KindMalformed)
	}
	u, err := c.url("subscriptions/" + segment(id))
	if err != nil {
		return time.Time{}, err
	}
	data, err := c.send(ctx, http.MethodPatch, u, request{body: body})
	if err != nil {
		return time.Time{}, err
	}
	s, err := subscriptionOf(data)
	return s.Expires, err
}

// DeleteSubscription deletes a subscription. KindNotFound when it is gone.
func (c *Client) DeleteSubscription(ctx context.Context, id string) error {
	u, err := c.url("subscriptions/" + segment(id))
	if err != nil {
		return err
	}
	_, err = c.send(ctx, http.MethodDelete, u, request{})
	return err
}

// graphTime is t as Graph takes it: UTC with fractional seconds.
func graphTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// subscriptionPage is the subscriptions of a listing page; entries that are not one are left out.
func subscriptionPage(data []byte) ([]Subscription, error) {
	root, err := rootObject(data)
	if err != nil {
		return nil, err
	}
	var entries []json.RawMessage
	if json.Unmarshal(root["value"], &entries) != nil {
		return nil, fail(KindMalformed)
	}
	var out []Subscription
	for _, e := range entries {
		if s, ok := subscriptionFrom(e); ok {
			out = append(out, s)
		}
	}
	return out, nil
}

// subscriptionOf is a subscription answer.
func subscriptionOf(data []byte) (Subscription, error) {
	if s, ok := subscriptionFrom(data); ok {
		return s, nil
	}
	return Subscription{}, fail(KindMalformed)
}

func subscriptionFrom(data []byte) (Subscription, bool) {
	var in map[string]any
	if json.Unmarshal(data, &in) != nil || in == nil {
		return Subscription{}, false
	}
	field := func(k string) string {
		v, _ := in[k].(string)
		if len(v) > maxSubscriptionField {
			return ""
		}
		return v
	}
	s := Subscription{ID: field("id"), Resource: field("resource"), ChangeType: field("changeType"),
		NotificationURL: field("notificationUrl")}
	stamp := field("expirationDateTime")
	expires, err := time.Parse(time.RFC3339Nano, stamp)
	if s.ID == "" || s.Resource == "" || s.ChangeType == "" || !isReachable(s.NotificationURL) || len(stamp) > 64 || err != nil {
		return Subscription{}, false
	}
	s.Expires = expires
	return s, true
}
