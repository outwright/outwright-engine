// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"net"
	"strings"
)

// IsHostName is whether name is a host name: ASCII letters, digits and hyphens (and underscores
// for service labels when allowUnderscore), labels of 1 to 63 characters that neither start nor
// end with a hyphen, 253 characters in all.
func IsHostName(name string, allowUnderscore bool) bool {
	if name == "" || len(name) > 253 {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) < 1 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' ||
				allowUnderscore && c == '_'
			if !ok {
				return false
			}
		}
	}
	return true
}

// IsServerHost is whether host names a server as a dialer takes it: a host name (underscores and
// a final dot allowed, as some own servers have them), or an IPv4 or IPv6 address (with its zone).
func IsServerHost(host string) bool {
	if address, zone, zoned := strings.Cut(host, "%"); zoned {
		ip := net.ParseIP(address)
		return ip != nil && ip.To4() == nil && IsHostName(zone, true)
	}
	return net.ParseIP(host) != nil || IsHostName(strings.TrimSuffix(host, "."), true)
}
