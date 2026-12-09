// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

import (
	"strconv"
	"strings"
)

// Compatible is whether a client of build version client may use a daemon of build version
// daemon. The major must match. With checkMinor (a client shipped with its daemon: the CLI, the
// MCP shim) the daemon's minor must be at least the client's, and dev builds are compatible with
// each other only. Without it (a client that reads the catalog) a dev daemon is accepted. Patch
// is never compared.
func Compatible(client, daemon string, checkMinor bool) bool {
	clientDev, daemonDev := isDev(client), isDev(daemon)
	if checkMinor && (clientDev || daemonDev) {
		return clientDev && daemonDev
	}
	if !checkMinor && daemonDev {
		return true
	}
	cMajor, cMinor, ok := majorMinor(client)
	if !ok {
		return false
	}
	dMajor, dMinor, ok := majorMinor(daemon)
	if !ok || cMajor != dMajor {
		return false
	}
	return !checkMinor || dMinor >= cMinor
}

func isDev(v string) bool { return strings.HasPrefix(v, "dev-") }

// IsDev is whether v is a development build's version (make daemon's dev-<commit>).
func IsDev(v string) bool { return isDev(v) }

// majorMinor reads a version's major and minor, with or without a leading v, ignoring the patch
// and any suffix; false for anything that is not a version.
func majorMinor(v string) (major, minor int, ok bool) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if cut := strings.IndexAny(v, "-+"); cut >= 0 {
		v = v[:cut]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil || major < 0 {
		return 0, 0, false
	}
	minor, err = strconv.Atoi(parts[1])
	if err != nil || minor < 0 {
		return 0, 0, false
	}
	return major, minor, true
}

// Stale is whether a client shipped with its daemon should stop the daemon it reached and start
// its own: the daemon is older (a lower major, or a lower minor of the same major), or its version
// is not one. A newer daemon is never stale. A dev build and a stamped one never replace each
// other's daemon: a dev CLI reaching the owner's daemon would otherwise put a dev daemon on the
// owner's real store, and migrate it.
func Stale(client, daemon string) bool {
	if isDev(client) || isDev(daemon) {
		return false
	}
	dMajor, dMinor, ok := majorMinor(daemon)
	if !ok {
		return true
	}
	cMajor, cMinor, ok := majorMinor(client)
	if !ok {
		return false
	}
	return dMajor < cMajor || dMajor == cMajor && dMinor < cMinor
}
