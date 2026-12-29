// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DeviceGrantType is the device authorization grant's grant type (RFC 8628 section 3.4).
const DeviceGrantType = "urn:ietf:params:oauth:grant-type:device_code"

// DeviceCode is a device authorization answer (RFC 8628 section 3.2): the code this device polls
// with, the code and page the owner approves it on, how long it lasts and how often to poll, in
// seconds.
type DeviceCode struct {
	DeviceCode, UserCode, VerificationURI, VerificationURIComplete string
	ExpiresIn, Interval                                            int
}

// The device grant's endings other than tokens.
var (
	// ErrDeviceDeclined is the owner turning the sign-in down on the page (access_denied).
	ErrDeviceDeclined = &Error{Kind: KindRefused, Code: "access_denied"}
	// ErrDeviceExpired is the code running out before the owner approved it (expired_token).
	ErrDeviceExpired = &Error{Kind: KindRefused, Code: "expired_token"}
)

const (
	// maxDeviceText bounds a device code, a user code and a page.
	maxDeviceText = 2048
	// maxDeviceLife bounds how long a device code is polled for, whatever the server says.
	maxDeviceLife = 30 * 60
	// defaultInterval is the poll interval when the server names none (RFC 8628 section 3.2).
	defaultInterval = 5
	// maxInterval bounds the poll interval, slow_down's included.
	maxInterval = 60
	// slowDownStep is what slow_down adds to the interval (RFC 8628 section 3.5).
	slowDownStep = 5
)

// StartDevice asks endpoint, the device authorization endpoint, for a device code for clientID
// and scopes (RFC 8628 section 3.1). h nil is this package's client; no redirect is followed.
func StartDevice(ctx context.Context, h *http.Client, endpoint, clientID string, scopes []string) (DeviceCode, error) {
	u, err := url.Parse(endpoint)
	if err != nil || !secure(u) {
		return DeviceCode{}, fail(KindTransport)
	}
	form := url.Values{"client_id": {clientID}}
	if len(scopes) > 0 {
		form.Set("scope", strings.Join(scopes, " "))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return DeviceCode{}, fail(KindTransport)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient(h).Do(req)
	if err != nil {
		return DeviceCode{}, transportErr(err)
	}
	defer resp.Body.Close()
	var body bytes.Buffer
	if _, err := io.Copy(&body, io.LimitReader(resp.Body, maxAnswer+1)); err != nil {
		return DeviceCode{}, &Error{Kind: KindTransport, Err: cause(err)}
	}
	return parseDeviceCode(body.Bytes(), resp.StatusCode)
}

// parseDeviceCode is the device authorization answer in body, or the typed reason it is not one.
// Hostile: every page must be a secure URL, every text bounded.
func parseDeviceCode(body []byte, status int) (DeviceCode, error) {
	if len(body) > maxAnswer {
		return DeviceCode{}, fail(KindMalformed)
	}
	var a struct {
		DeviceCode       string `json:"device_code"`
		UserCode         string `json:"user_code"`
		Verification     string `json:"verification_uri"`
		Complete         string `json:"verification_uri_complete"`
		ExpiresIn        int    `json:"expires_in"`
		Interval         int    `json:"interval"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	valid := json.Unmarshal(body, &a) == nil
	if status != http.StatusOK {
		if (status == http.StatusBadRequest || status == http.StatusUnauthorized) && valid && a.Error != "" {
			return DeviceCode{}, refusal(a.Error, a.ErrorDescription)
		}
		return DeviceCode{}, &Error{Kind: KindHTTP, Status: status}
	}
	if !valid || a.DeviceCode == "" || a.UserCode == "" || a.ExpiresIn <= 0 || a.Interval < 0 ||
		len(a.DeviceCode) > maxDeviceText || len(a.UserCode) > maxDeviceText || !secureURL(a.Verification) ||
		len(a.Verification) > maxDeviceText || (a.Complete != "" && (!secureURL(a.Complete) || len(a.Complete) > maxDeviceText)) {
		return DeviceCode{}, fail(KindMalformed)
	}
	interval := a.Interval
	if interval == 0 {
		interval = defaultInterval
	}
	return DeviceCode{DeviceCode: a.DeviceCode, UserCode: clean(a.UserCode, maxDeviceText), VerificationURI: a.Verification,
		VerificationURIComplete: a.Complete, ExpiresIn: min(a.ExpiresIn, maxDeviceLife), Interval: min(interval, maxInterval)}, nil
}

// PollDevice polls tokenEndpoint for dc's tokens until the owner approves (its tokens), declines
// (ErrDeviceDeclined), or the code runs out (ErrDeviceExpired), waiting dc's interval before each
// poll and five seconds more after each slow_down (RFC 8628 sections 3.4 and 3.5). after nil is
// time.After; tests fire it by hand. h nil is this package's client.
func PollDevice(ctx context.Context, h *http.Client, tokenEndpoint, clientID string, dc DeviceCode,
	after func(time.Duration) <-chan time.Time) (Tokens, error) {
	if after == nil {
		after = time.After
	}
	c := Client{Token: tokenEndpoint, ClientID: clientID, HTTP: h}
	form := url.Values{"grant_type": {DeviceGrantType}, "device_code": {dc.DeviceCode}, "client_id": {clientID}}
	interval := max(dc.Interval, 1)
	start := time.Now()
	for waited := time.Duration(0); ; {
		// The time waited counts the polls' own, as the server's clock does.
		if waited = max(waited, time.Since(start)); waited >= time.Duration(dc.ExpiresIn)*time.Second {
			return Tokens{}, ErrDeviceExpired
		}
		select {
		case <-ctx.Done():
			return Tokens{}, &Error{Kind: KindCancelled, Err: ctx.Err()}
		case <-after(time.Duration(interval) * time.Second):
		}
		waited += time.Duration(interval) * time.Second
		tokens, err := c.token(ctx, form)
		var e *Error
		switch {
		case err == nil:
			return tokens, nil
		case errors.As(err, &e) && e.Kind == KindRefused && e.Code == "authorization_pending":
		case errors.As(err, &e) && e.Kind == KindRefused && e.Code == "slow_down":
			interval = min(interval+slowDownStep, maxInterval)
		case passing(err):
			// The network or the server failing for a moment: polled again until the code runs out.
		default:
			return Tokens{}, err
		}
	}
}

// passing is a poll's failure a wait mends: no answer, or the server busy or failing for now.
func passing(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	return e.Kind == KindTransport || e.Kind == KindHTTP && (e.Status >= 500 || e.Status == http.StatusTooManyRequests)
}
