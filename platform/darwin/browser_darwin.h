// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// The default browser through NSWorkspace (browser_darwin.m), for browser_darwin.go.

// ow_browser_open opens url in the owner's default browser: 1 when it was handed over, 0 when
// it is not a URL or nothing would open it.
int ow_browser_open(const char *url);
