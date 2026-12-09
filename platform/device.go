// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package platform

import (
	"os"
	"strings"
)

// Device is this device's name as its system gives it (on a phone, "iPhone" or "iPad"); "" when
// the system names none. A setup carries it: in the pairing code and the setup it makes.
type Device interface {
	Name() string
}

// DeviceName is the name a setup gives this device: the system's, else the host name without the
// local domain, else "Device". A loopback host name ("localhost", which a phone has) is none: the
// other device would show it.
func (s Services) DeviceName() string {
	system := ""
	if s.Device != nil {
		system = s.Device.Name()
	}
	host, err := os.Hostname()
	return nameFor(system, host, err)
}

// nameFor is DeviceName from the system's name for the device and the host name.
func nameFor(system, host string, hostErr error) string {
	if name := strings.TrimSpace(system); name != "" {
		return name
	}
	host = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(host), ".local"))
	if hostErr != nil || host == "" || isLocalhost(host) {
		return "Device"
	}
	return host
}

// isLocalhost is a host name that names only the loopback: "localhost", or one in its domain.
func isLocalhost(host string) bool {
	first, _, _ := strings.Cut(strings.ToLower(host), ".")
	return first == "localhost"
}
