// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/httpx"
)

// ErrNoOffer is metadata that is not a usable offer of OAuth: missing, malformed, redirected, or
// naming another resource or issuer. The reason is wrapped with it.
var ErrNoOffer = errors.New("oauth: the server offers no usable sign-in")

// noOffer is ErrNoOffer with its reason, a fixed text of ours (never the server's).
func noOffer(reason string) error { return fmt.Errorf("%w: %s", ErrNoOffer, reason) }

const (
	// maxURL bounds a URL read from metadata.
	maxURL = 2048
	// maxEntries bounds the URL lists read from metadata.
	maxEntries = 32
	// maxScope bounds one scope name read from metadata.
	maxScope = 256
	// maxChallenges and maxChallenge bound the WWW-Authenticate headers read.
	maxChallenges = 16
	maxChallenge  = 8 << 10
)

// ResourceMetadata is a protected resource's metadata (RFC 9728): the resource it describes and
// the authorization servers whose tokens it takes.
type ResourceMetadata struct {
	// Resource is the resource identifier, the endpoint asked.
	Resource string
	// AuthorizationServers are the issuers whose tokens the resource takes, at least one.
	AuthorizationServers []string
	// ProtectedResources are more resources the metadata names (the profile's protected_resources),
	// when it names any.
	ProtectedResources []string
}

// ServerMetadata is an authorization server's metadata (RFC 8414): its endpoints and what it
// offers. Every endpoint is https (plain http only on this computer, for the tests).
type ServerMetadata struct {
	Issuer, Authorize, Token string
	// Registration is the dynamic registration endpoint (RFC 7591); "" when none is offered.
	Registration string
	// ClientDocuments is whether the server takes a Client ID Metadata Document's URL as a client id.
	ClientDocuments bool
	// Scopes are the scopes the server lists (scopes_supported), at most maxScopes.
	Scopes []string
	// S256 is whether the server takes PKCE's S256 challenge.
	S256 bool
	// IssuerInRedirect is whether every authorization response names the issuer (RFC 9207), so one
	// without it is refused.
	IssuerInRedirect bool
	// DeviceAuthorization is the device authorization endpoint (RFC 8628), "" when the server
	// does not offer the device grant (or does not list it among its grant types).
	DeviceAuthorization string
}

// ReadResourceMetadata is the protected-resource metadata of endpoint (RFC 9728 section 3): an
// unauthenticated GET of endpoint whose 401 names the metadata's URL in a Bearer challenge's
// resource_metadata, else the metadata at the well-known URL for endpoint. The metadata's resource
// must be endpoint. h nil is this package's client; no redirect is followed with either.
func ReadResourceMetadata(ctx context.Context, h *http.Client, endpoint string) (ResourceMetadata, error) {
	u, err := url.Parse(endpoint)
	if err != nil || !secure(u) || len(endpoint) > maxURL {
		return ResourceMetadata{}, noOffer("the resource is not a secure URL")
	}
	status, header, _, err := get(ctx, h, endpoint)
	if err != nil {
		return ResourceMetadata{}, err
	}
	where := ""
	if status == http.StatusUnauthorized {
		where = bearerParam(header.Values("WWW-Authenticate"), "resource_metadata")
	}
	if where == "" {
		where = wellKnown(u, "oauth-protected-resource")
	}
	status, _, body, err := get(ctx, h, where)
	if err != nil {
		return ResourceMetadata{}, err
	}
	if status != http.StatusOK {
		return ResourceMetadata{}, noOffer("no protected-resource metadata")
	}
	return parseResourceMetadata(body, endpoint)
}

// parseResourceMetadata is the protected-resource metadata in body for the resource endpoint.
func parseResourceMetadata(body []byte, endpoint string) (ResourceMetadata, error) {
	if len(body) > maxAnswer {
		return ResourceMetadata{}, noOffer("the metadata is too large")
	}
	var doc struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		ProtectedResources   []string `json:"protected_resources"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return ResourceMetadata{}, noOffer("the metadata is malformed")
	}
	if doc.Resource != endpoint {
		return ResourceMetadata{}, noOffer("the metadata is another resource's")
	}
	m := ResourceMetadata{Resource: doc.Resource, AuthorizationServers: secureURLs(doc.AuthorizationServers),
		ProtectedResources: secureURLs(doc.ProtectedResources)}
	if len(m.AuthorizationServers) == 0 {
		return ResourceMetadata{}, noOffer("the metadata names no authorization server")
	}
	return m, nil
}

// ReadServerMetadata is issuer's authorization server metadata: at the oauth-authorization-server
// well-known URL (RFC 8414 section 3.1), else at issuer + /.well-known/openid-configuration. A
// redirect is no offer, and so is metadata whose issuer is not issuer exactly.
func ReadServerMetadata(ctx context.Context, h *http.Client, issuer string) (ServerMetadata, error) {
	u, err := url.Parse(issuer)
	if err != nil || !secure(u) || u.RawQuery != "" || u.Fragment != "" || len(issuer) > maxURL {
		return ServerMetadata{}, noOffer("the issuer is not a secure URL")
	}
	status, _, body, err := get(ctx, h, wellKnown(u, "oauth-authorization-server"))
	if err != nil {
		return ServerMetadata{}, err
	}
	if status >= 300 && status < 400 {
		return ServerMetadata{}, noOffer("the metadata redirects")
	}
	if status != http.StatusOK {
		status, _, body, err = get(ctx, h, strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration")
		if err != nil {
			return ServerMetadata{}, err
		}
		if status != http.StatusOK {
			return ServerMetadata{}, noOffer("no authorization server metadata")
		}
	}
	return parseServerMetadata(body, issuer)
}

// parseServerMetadata is the authorization server metadata in body for issuer.
func parseServerMetadata(body []byte, issuer string) (ServerMetadata, error) {
	if len(body) > maxAnswer {
		return ServerMetadata{}, noOffer("the metadata is too large")
	}
	var doc struct {
		Issuer           string   `json:"issuer"`
		Authorize        string   `json:"authorization_endpoint"`
		Token            string   `json:"token_endpoint"`
		Registration     string   `json:"registration_endpoint"`
		ClientDocuments  bool     `json:"client_id_metadata_document_supported"`
		Scopes           []string `json:"scopes_supported"`
		Methods          []string `json:"code_challenge_methods_supported"`
		IssuerInRedirect bool     `json:"authorization_response_iss_parameter_supported"`
		Device           string   `json:"device_authorization_endpoint"`
		Grants           []string `json:"grant_types_supported"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return ServerMetadata{}, noOffer("the metadata is malformed")
	}
	if doc.Issuer != issuer {
		return ServerMetadata{}, noOffer("the metadata is another issuer's")
	}
	if !secureURL(doc.Authorize) || !secureURL(doc.Token) || (doc.Registration != "" && !secureURL(doc.Registration)) {
		return ServerMetadata{}, noOffer("an endpoint is not a secure URL")
	}
	m := ServerMetadata{Issuer: doc.Issuer, Authorize: doc.Authorize, Token: doc.Token, Registration: doc.Registration,
		ClientDocuments: doc.ClientDocuments, S256: slices.Contains(doc.Methods, "S256"), IssuerInRedirect: doc.IssuerInRedirect}
	if doc.Device != "" && secureURL(doc.Device) && slices.Contains(doc.Grants, DeviceGrantType) {
		m.DeviceAuthorization = doc.Device
	}
	for _, s := range doc.Scopes {
		if len(m.Scopes) == maxScopes {
			break
		}
		if scopeToken(s) {
			m.Scopes = append(m.Scopes, s)
		}
	}
	return m, nil
}

// OpenIDConfiguration is the openid-configuration URL an OAUTHBEARER failure names (RFC 7628
// section 3.2.2), given the failure's JSON already base64-decoded; false when it names no secure
// URL.
func OpenIDConfiguration(failure []byte) (string, bool) {
	if len(failure) > maxAnswer {
		return "", false
	}
	var doc struct {
		OpenID string `json:"openid-configuration"`
	}
	if json.Unmarshal(failure, &doc) != nil || !secureURL(doc.OpenID) {
		return "", false
	}
	return doc.OpenID, true
}

// get is an unauthenticated GET of target with no redirect followed: the status, the headers and
// the body (more than maxAnswer is cut at maxAnswer+1, which the parsers refuse).
func get(ctx context.Context, h *http.Client, target string) (int, http.Header, []byte, error) {
	u, err := url.Parse(target)
	if err != nil || !secure(u) {
		return 0, nil, nil, noOffer("not a secure URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, nil, nil, fail(KindTransport)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient(h).Do(req)
	if err != nil {
		return 0, nil, nil, transportErr(err)
	}
	defer resp.Body.Close()
	var body bytes.Buffer
	if _, err := io.Copy(&body, io.LimitReader(resp.Body, maxAnswer+1)); err != nil {
		return 0, nil, nil, &Error{Kind: KindTransport, Err: cause(err)}
	}
	return resp.StatusCode, resp.Header, body.Bytes(), nil
}

// httpClient is h following no redirect, or this package's own client when h is nil.
func httpClient(h *http.Client) *http.Client {
	if h == nil {
		return defaultHTTP()
	}
	return httpx.NoRedirects(h)
}

// wellKnown is the well-known URL named suffix for u: /.well-known/<suffix> inserted between the
// host and the path, the path's lone slash dropped (RFC 8414 section 3.1, RFC 9728 section 3.1).
func wellKnown(u *url.URL, suffix string) string {
	path := u.EscapedPath()
	if path == "/" {
		path = ""
	}
	w := url.URL{Scheme: u.Scheme, Host: u.Host}
	return w.String() + "/.well-known/" + suffix + path + queryOf(u)
}

func queryOf(u *url.URL) string {
	if u.RawQuery == "" {
		return ""
	}
	return "?" + u.RawQuery
}

// secureURL is whether s is a secure absolute URL of bounded length with no fragment.
func secureURL(s string) bool {
	if s == "" || len(s) > maxURL {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && secure(u) && u.Fragment == "" && u.User == nil
}

// secureURLs is the secure URLs in list, at most maxEntries.
func secureURLs(list []string) []string {
	var out []string
	for _, s := range list {
		if len(out) == maxEntries {
			break
		}
		if secureURL(s) {
			out = append(out, s)
		}
	}
	return out
}

// scopeToken is whether s is one scope (RFC 6749 section 3.3) of bounded length.
func scopeToken(s string) bool {
	if s == "" || len(s) > maxScope {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if c < 0x21 || c == 0x22 || c == 0x5c || c > 0x7e {
			return false
		}
	}
	return true
}

// bearerParam is the value of the auth-param name in a Bearer challenge among the
// WWW-Authenticate values (RFC 9110 section 11.6.1); "" when none carries it.
func bearerParam(values []string, name string) string {
	for i, v := range values {
		if i == maxChallenges {
			break
		}
		if len(v) > maxChallenge {
			continue
		}
		if p := challengeParam(v, "Bearer", name); p != "" {
			return p
		}
	}
	return ""
}

// challengeParam reads one WWW-Authenticate value, challenges and their auth-params, and gives
// name's value in the challenge of scheme. What it cannot read is skipped a byte at a time, so it
// always ends.
func challengeParam(h, scheme, name string) string {
	current := ""
	for h != "" {
		h = strings.TrimLeft(h, " \t,")
		tok, rest := cutToken(h)
		if tok == "" {
			if h != "" {
				h = h[1:]
			}
			continue
		}
		after := strings.TrimLeft(rest, " \t")
		if !strings.HasPrefix(after, "=") {
			current = tok
			h = rest
			continue
		}
		value := strings.TrimLeft(after[1:], " \t")
		if strings.HasPrefix(value, "=") || value == "" || strings.HasPrefix(value, ",") {
			// A token68 (a scheme's credentials, ending in "="): skip its padding.
			current = tok
			h = strings.TrimLeft(after, "=")
			continue
		}
		var val string
		if strings.HasPrefix(value, `"`) {
			var ok bool
			val, rest, ok = quoted(value)
			if !ok {
				return ""
			}
		} else {
			val, rest = cutToken(value)
		}
		if strings.EqualFold(current, scheme) && strings.EqualFold(tok, name) {
			return val
		}
		h = rest
	}
	return ""
}

// cutToken is the token (RFC 9110 section 5.6.2) at the start of s and what follows it.
func cutToken(s string) (string, string) {
	i := 0
	for i < len(s) && tchar(s[i]) {
		i++
	}
	return s[:i], s[i:]
}

func tchar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

// quoted is the quoted-string at the start of s (which starts with a quote), unescaped, and what
// follows it; false when it does not end.
func quoted(s string) (string, string, bool) {
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch c := s[i]; c {
		case '"':
			return b.String(), s[i+1:], true
		case '\\':
			if i+1 >= len(s) {
				return "", "", false
			}
			i++
			b.WriteByte(s[i])
		default:
			b.WriteByte(c)
		}
	}
	return "", "", false
}
