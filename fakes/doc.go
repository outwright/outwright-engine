// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package fakes is test support: in-process fake servers on loopback, as Sources/OutwrightFakes
// is for the app. It is never a dependency of a product package (arch_test.go holds it). Each
// server is a package of its own: imapserver, smtpserver, davserver, graphserver, jmapserver
// (JMAP mail and push), oauthserver and httpserver.
package fakes
