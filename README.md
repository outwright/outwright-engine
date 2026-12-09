<!-- SPDX-FileCopyrightText: Outwright contributors -->
<!-- SPDX-License-Identifier: MIT OR Apache-2.0 -->

# Outwright engine

The engine of [Outwright](https://outwright.app), in Go: it keeps your mail, calendar and contacts
on your own device and does all the mail work for every Outwright client, whatever it runs on. On a
computer it runs as the daemon `outwrightd`, shared by the clients there: the Mac app, and the
`outwright` command, which talks to it from a terminal or as an MCP server for AI tools. In the
iPhone and iPad app it is linked into the app itself. Every client speaks the same protocol to it,
so a new one (another desktop, a TV) is written against that alone. It speaks IMAP and SMTP, CalDAV
and CardDAV against any server, but well tested towards Stalwart and Dovecot. It also speaks IMAP
towards Gmail, and Graph towards Microsoft.

This repository is the open engine. Outwright for Mac (Outwright.app), which carries the daemon and
the command inside it, and Outwright for iPhone and iPad, which links it, are built from it with a
few closed parts added; what is here builds and runs on its own.

The daemon runs on macOS only for now: it keeps passwords in the keychain and asks through the
Mac's own alerts. Support for Linux and Windows is not yet added.

## Install

Outwright for Mac (macOS 26 or later), signed and notarized, installs with Homebrew, which also puts `outwright` on the PATH:

```sh
brew tap outwright/tap
brew install outwright
```

It also comes as an installer (a `.pkg`) on [Outwright's releases](https://github.com/outwright/outwright-apple/releases); after that install, the app's Command line and agents setting puts `outwright` on the PATH. More on [outwright.app](https://outwright.app/).

To use it from Claude Code:

```sh
claude mcp add outwright -- outwright mcp
```

## Build and test

```sh
go build ./...
go test ./...
```

## Licence

MIT or Apache-2.0, at your choice: [LICENSE-MIT](LICENSE-MIT), [LICENSE-APACHE](LICENSE-APACHE).
