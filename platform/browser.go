// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package platform

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
)

// Browser opens a web page in the owner's default browser, as a sign-in does.
type Browser interface {
	// Open shows the page at url; it does not wait for the owner.
	Open(ctx context.Context, url string) error
}

// ErrNotWebAddress is a URL a Browser does not open: anything but https, and plain http to this
// computer.
var ErrNotWebAddress = errors.New("platform: not a web address to open")

// CheckWebAddress is nil for a URL a Browser may open: https with a host, or http to this
// computer; else ErrNotWebAddress. No file, script or application URL reaches the browser.
func CheckWebAddress(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return ErrNotWebAddress
	}
	host := u.Hostname()
	switch strings.ToLower(u.Scheme) {
	case "https":
		if host != "" {
			return nil
		}
	case "http":
		if strings.EqualFold(host, "localhost") {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return ErrNotWebAddress
}
