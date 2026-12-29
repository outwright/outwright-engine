// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/lineconn"
)

// maxResponse caps every answer the relay gives.
const maxResponse = 64 * 1024

// SecretHeader carries the device's secret; Authorization is the app's own proof's.
const SecretHeader = "X-Device-Secret"

// Environment is which APNs host the relay uses for the device.
type Environment string

// The APNs environments.
const (
	Production  Environment = "production"
	Development Environment = "development"
)

// Device is a device the relay registered. Kept only in the secret store.
type Device struct {
	ID     string `json:"deviceID"`
	Secret string `json:"secret"`
}

// Subscription is a relay subscription: its id and the address the mail server pushes to.
type Subscription struct {
	ID      string   `json:"id"`
	PushURL *url.URL `json:"-"`
}

// Client is the relay's HTTPS API (Base is its …/v1). Plain http goes only to loopback, for tests.
type Client struct {
	Base *url.URL
	// HTTP sends the requests; its transport proves the app to the relay (compose.Options.RelayAuth).
	HTTP *http.Client
	// MaxAnswer is the longest answer read; zero is 64 KiB. Only tests set it, to cross it with
	// little data.
	MaxAnswer int64
}

type subscribeAnswer struct {
	SubscriptionID string `json:"subscriptionId"`
	PushURL        string `json:"pushURL"`
}

// RegisterDevice registers the device with its APNs token.
func (c *Client) RegisterDevice(ctx context.Context, token []byte, env Environment) (Device, error) {
	body := map[string]string{"token": hex.EncodeToString(token), "environment": string(env)}
	_, data, err := c.send(ctx, "POST", "devices", body, "", 201)
	if err != nil {
		return Device{}, err
	}
	var a struct {
		DeviceID     string `json:"deviceId"`
		DeviceSecret string `json:"deviceSecret"`
	}
	if err := decode(data, &a); err != nil || a.DeviceID == "" || a.DeviceSecret == "" {
		return Device{}, ErrMalformed
	}
	return Device{ID: a.DeviceID, Secret: a.DeviceSecret}, nil
}

// UpdateToken gives the relay the device's new APNs token.
func (c *Client) UpdateToken(ctx context.Context, token []byte, d Device) error {
	seg, err := segment(d.ID)
	if err != nil {
		return err
	}
	_, _, err = c.send(ctx, "PUT", "devices/"+seg+"/token", map[string]string{"token": hex.EncodeToString(token)}, d.Secret, 204)
	return err
}

// RemoveDevice forgets the device at the relay.
func (c *Client) RemoveDevice(ctx context.Context, d Device) error {
	seg, err := segment(d.ID)
	if err != nil {
		return err
	}
	_, _, err = c.send(ctx, "DELETE", "devices/"+seg, nil, d.Secret, 204)
	return err
}

// Subscribe makes a subscription for the device.
func (c *Client) Subscribe(ctx context.Context, d Device) (Subscription, error) {
	_, data, err := c.send(ctx, "POST", "subscriptions", struct{}{}, d.Secret, 201)
	if err != nil {
		return Subscription{}, err
	}
	var a subscribeAnswer
	if err := decode(data, &a); err != nil {
		return Subscription{}, err
	}
	u, err := pushURL(a.PushURL)
	if err != nil || a.SubscriptionID == "" {
		return Subscription{}, ErrMalformed
	}
	return Subscription{ID: a.SubscriptionID, PushURL: u}, nil
}

// pushURL is the address a mail server pushes to: https, or plain http to loopback.
func pushURL(text string) (*url.URL, error) {
	u, err := url.Parse(text)
	if err != nil || !(u.Scheme == "https" || isLoopback(u)) || u.Host == "" {
		return nil, ErrMalformed
	}
	return u, nil
}

// PendingBody is the body the relay holds for the subscription, nil when none.
func (c *Client) PendingBody(ctx context.Context, s Subscription, d Device) ([]byte, error) {
	seg, err := segment(s.ID)
	if err != nil {
		return nil, err
	}
	status, data, err := c.send(ctx, "GET", "subscriptions/"+seg+"/pending", nil, d.Secret, 200, 204)
	if err != nil || status == 204 {
		return nil, err
	}
	var a struct {
		Body string `json:"body"`
	}
	if err := decode(data, &a); err != nil {
		return nil, err
	}
	b, err := base64.StdEncoding.DecodeString(a.Body)
	if err != nil {
		return nil, ErrMalformed
	}
	return b, nil
}

// Activate tells the relay the subscription is set up: it pushes from now on.
func (c *Client) Activate(ctx context.Context, s Subscription, d Device) error {
	seg, err := segment(s.ID)
	if err != nil {
		return err
	}
	_, _, err = c.send(ctx, "POST", "subscriptions/"+seg+"/activate", nil, d.Secret, 204)
	return err
}

// Unsubscribe removes the subscription.
func (c *Client) Unsubscribe(ctx context.Context, s Subscription, d Device) error {
	seg, err := segment(s.ID)
	if err != nil {
		return err
	}
	_, _, err = c.send(ctx, "DELETE", "subscriptions/"+seg, nil, d.Secret, 204)
	return err
}

// DeviceCall is a device-authenticated call to path (segments only, no query) under the base, for
// a push method's own routes: the status and body whatever the status. A path with anything but
// base64url segments is ErrNotSent, and nothing is sent.
func (c *Client) DeviceCall(ctx context.Context, d Device, method, path string, body []byte) (int, []byte, error) {
	segments := strings.Split(path, "/")
	if path == "" || len(segments) > 8 {
		return 0, nil, ErrNotSent
	}
	for _, s := range segments {
		if _, err := segment(s); err != nil {
			return 0, nil, err
		}
	}
	return c.exchange(ctx, method, path, body, d.Secret)
}

func (c *Client) send(ctx context.Context, method, path string, body any, secret string, expect ...int) (int, []byte, error) {
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return 0, nil, ErrNotSent
		}
	}
	status, data, err := c.exchange(ctx, method, path, raw, secret)
	if err != nil {
		return 0, nil, err
	}
	for _, e := range expect {
		if status == e {
			return status, data, nil
		}
	}
	switch status {
	case 409:
		return 0, nil, ErrLimit
	case 429:
		return 0, nil, ErrRateLimited
	case 403:
		return 0, nil, ErrRefused
	}
	return 0, nil, &HTTPError{Status: status}
}

func (c *Client) exchange(ctx context.Context, method, path string, body []byte, secret string) (int, []byte, error) {
	if c.Base == nil || !(c.Base.Scheme == "https" || isLoopback(c.Base)) {
		return 0, nil, ErrTransport
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	target := c.Base.JoinPath(path)
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), reader)
	if err != nil {
		return 0, nil, ErrNotSent
	}
	req.Header.Set("Accept", "application/json")
	if secret != "" {
		req.Header.Set(SecretHeader, lineconn.Clean(secret))
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpx.NoRedirects(c.HTTP).Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, nil, ErrTimeout
		}
		return 0, nil, transport(err)
	}
	defer resp.Body.Close()
	// A 401 with the DPoP challenge refuses the app, not the device, whose own 401 has none.
	if scheme, _, _ := strings.Cut(resp.Header.Get("WWW-Authenticate"), " "); resp.StatusCode == 401 && strings.EqualFold(scheme, "DPoP") {
		return 0, nil, ErrRefused
	}
	limit := int64(maxResponse)
	if c.MaxAnswer > 0 {
		limit = c.MaxAnswer
	}
	data, err := httpx.ReadCapped(resp, limit)
	switch {
	case errors.Is(err, httpx.ErrTooLarge):
		return 0, nil, ErrMalformed
	case err != nil:
		return 0, nil, transport(err)
	}
	return resp.StatusCode, data, nil
}

// transport is ErrTransport carrying the network's cause; a url.Error gives only its cause, so
// the address asked (its path names a device or subscription) stays out of the text.
func transport(err error) error {
	if u, ok := errors.AsType[*url.Error](err); ok {
		err = u.Err
	}
	return fmt.Errorf("%w: %w", ErrTransport, err)
}

func decode(data []byte, v any) error {
	if json.Unmarshal(data, v) != nil {
		return ErrMalformed
	}
	return nil
}

// segment is an id from the relay put into a path as one segment only.
func segment(id string) (string, error) {
	if id == "" {
		return "", ErrNotSent
	}
	for _, r := range id {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return "", ErrNotSent
		}
	}
	return id, nil
}

// isLoopback is plain http to this computer.
func isLoopback(u *url.URL) bool { return u.Scheme == "http" && httpx.IsLoopback(u.Hostname()) }
