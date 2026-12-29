// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Registration is what dynamic registration (RFC 7591) gave: the client id to sign in with. A
// public client has no secret; one the server sends anyway is not kept.
type Registration struct {
	ClientID string
}

// maxClientID bounds a registered client id: a server may encode the registration in it (Stalwart, up to 2048 bytes).
const maxClientID = 2048

// Register registers Outwright as a public client at endpoint (RFC 7591 section 3.1): its name,
// the one redirect, the authorization code and refresh token grants, no client authentication and
// no initial access token. h nil is this package's client; no redirect is followed with either.
func Register(ctx context.Context, h *http.Client, endpoint string, scopes []string, redirect string) (Registration, error) {
	return RegisterWith(ctx, h, endpoint, scopes, redirect, []string{"authorization_code", "refresh_token"})
}

// RegisterWith is Register asking for grants: the device grant (DeviceGrantType) beside the
// authorization code's, for a device that signs in approved on another.
func RegisterWith(ctx context.Context, h *http.Client, endpoint string, scopes []string, redirect string, grants []string) (Registration, error) {
	u, err := url.Parse(endpoint)
	if err != nil || !secure(u) {
		return Registration{}, fail(KindTransport)
	}
	ask := map[string]any{
		"client_name":                "Outwright",
		"redirect_uris":              []string{redirect},
		"grant_types":                grants,
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}
	if len(scopes) > 0 {
		ask["scope"] = strings.Join(scopes, " ")
	}
	payload, err := json.Marshal(ask)
	if err != nil {
		return Registration{}, fail(KindMalformed)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(payload))
	if err != nil {
		return Registration{}, fail(KindTransport)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient(h).Do(req)
	if err != nil {
		return Registration{}, transportErr(err)
	}
	defer resp.Body.Close()
	var body bytes.Buffer
	if _, err := io.Copy(&body, io.LimitReader(resp.Body, maxAnswer+1)); err != nil {
		return Registration{}, &Error{Kind: KindTransport, Err: cause(err)}
	}
	return parseRegistration(body.Bytes(), resp.StatusCode)
}

// parseRegistration is the registration in an answer from the registration endpoint (RFC 7591
// sections 3.2.1 and 3.2.2), or the typed reason it is not one.
func parseRegistration(body []byte, status int) (Registration, error) {
	if len(body) > maxAnswer {
		return Registration{}, fail(KindMalformed)
	}
	var a struct {
		ClientID string `json:"client_id"`
		Error    string `json:"error"`
	}
	valid := json.Unmarshal(body, &a) == nil
	if status != http.StatusCreated && status != http.StatusOK {
		if status == http.StatusBadRequest && valid && a.Error != "" {
			return Registration{}, refusal(a.Error, "")
		}
		return Registration{}, &Error{Kind: KindHTTP, Status: status}
	}
	if !valid || a.ClientID == "" || len(a.ClientID) > maxClientID || clean(a.ClientID, maxClientID) != a.ClientID {
		return Registration{}, fail(KindMalformed)
	}
	return Registration{ClientID: a.ClientID}, nil
}
