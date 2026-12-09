// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package graph speaks Graph v1.0: contacts and calendars,
// over HTTPS with a bearer token the caller hands out. Every answer is hostile: capped in size,
// read leniently (a property of the wrong type reads as empty), and listings bounded in pages.
// Errors carry no token, URL or server text. A provider supplies the base URL; nothing here names
// one.
//
// It is written here on net/http rather than on Microsoft's Graph SDK (msgraph-sdk-go), by choice:
//   - Every answer from outside must be capped, read as hostile, never panic and be fuzzed;
//     the SDK's generated models and parsers are outside those checks.
//   - Tokens, their renewal and "sign in again" belong to the engine's accounts service, and
//     errors map to the engine's own kinds; the SDK brings its own auth and request layers that
//     would be wired around, not used.
//   - The engine needs a narrow part of Graph (contacts, calendars, mail: a few dozen calls); the
//     SDK is generated from all of Graph, and its size would land in the app the phone links.
//   - The open engine keeps no Microsoft dependency in its go.mod.
package graph
