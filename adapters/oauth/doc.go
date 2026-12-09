// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package oauth signs in as a public native client: the authorization code flow with PKCE S256
// (RFC 6749, 7636, 8252), no client secret, the answer taken on a loopback listener. Tokens come
// back as model.Secret; nothing here keeps or logs them. A port of OAuthClient.swift,
// OAuthTokens.swift and OAuthError.swift; nothing here names a provider.
package oauth
