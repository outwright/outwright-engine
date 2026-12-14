// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package check is the engine as the phone will link it, bound with gomobile by make engine-ios
// so that nothing the phone can't build reaches these packages. engine/arch_test.go keeps the
// list complete.
package check

import (
	_ "github.com/outwright/outwright-engine/adapters"
	_ "github.com/outwright/outwright-engine/adapters/dav"
	_ "github.com/outwright/outwright-engine/adapters/deflate"
	_ "github.com/outwright/outwright-engine/adapters/doh"
	_ "github.com/outwright/outwright-engine/adapters/graph"
	_ "github.com/outwright/outwright-engine/adapters/httpx"
	_ "github.com/outwright/outwright-engine/adapters/ical"
	_ "github.com/outwright/outwright-engine/adapters/imap"
	_ "github.com/outwright/outwright-engine/adapters/jmap"
	_ "github.com/outwright/outwright-engine/adapters/lineconn"
	_ "github.com/outwright/outwright-engine/adapters/mime"
	_ "github.com/outwright/outwright-engine/adapters/oauth"
	_ "github.com/outwright/outwright-engine/adapters/relay"
	_ "github.com/outwright/outwright-engine/adapters/retry"
	_ "github.com/outwright/outwright-engine/adapters/setup"
	_ "github.com/outwright/outwright-engine/adapters/smtp"
	_ "github.com/outwright/outwright-engine/adapters/vcard"
	_ "github.com/outwright/outwright-engine/client"
	_ "github.com/outwright/outwright-engine/client/dates"
	_ "github.com/outwright/outwright-engine/client/files"
	_ "github.com/outwright/outwright-engine/client/mcp"
	_ "github.com/outwright/outwright-engine/client/names"
	_ "github.com/outwright/outwright-engine/commands"
	_ "github.com/outwright/outwright-engine/commands/accounts"
	_ "github.com/outwright/outwright-engine/commands/calendar"
	_ "github.com/outwright/outwright-engine/commands/contacts"
	_ "github.com/outwright/outwright-engine/commands/diagnostics"
	_ "github.com/outwright/outwright-engine/commands/mail"
	_ "github.com/outwright/outwright-engine/commands/push"
	_ "github.com/outwright/outwright-engine/commands/settings"
	_ "github.com/outwright/outwright-engine/commands/setup"
	_ "github.com/outwright/outwright-engine/commands/sync"
	_ "github.com/outwright/outwright-engine/commands/transfer"
	_ "github.com/outwright/outwright-engine/compose"
	_ "github.com/outwright/outwright-engine/model"
	_ "github.com/outwright/outwright-engine/platform"
	_ "github.com/outwright/outwright-engine/platform/fake"
	_ "github.com/outwright/outwright-engine/protocol"
	_ "github.com/outwright/outwright-engine/services"
	_ "github.com/outwright/outwright-engine/services/accounts"
	_ "github.com/outwright/outwright-engine/services/activity"
	_ "github.com/outwright/outwright-engine/services/calendar"
	_ "github.com/outwright/outwright-engine/services/contacts"
	_ "github.com/outwright/outwright-engine/services/davsync"
	_ "github.com/outwright/outwright-engine/services/diagnostics"
	_ "github.com/outwright/outwright-engine/services/gmail"
	_ "github.com/outwright/outwright-engine/services/mail"
	_ "github.com/outwright/outwright-engine/services/mail/writing"
	_ "github.com/outwright/outwright-engine/services/notices"
	_ "github.com/outwright/outwright-engine/services/push"
	_ "github.com/outwright/outwright-engine/services/setup"
	_ "github.com/outwright/outwright-engine/services/syncerr"
	_ "github.com/outwright/outwright-engine/store"
	_ "github.com/outwright/outwright-engine/transport"
)

// Ready is what gomobile binds: the check is the build itself.
func Ready() bool { return true }
