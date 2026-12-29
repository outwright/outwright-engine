// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package oneclick leaves a mailing list by one click (RFC 8058): a POST to the address the
// list's message names, made only when the owner asks.
package oneclick

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
)

// ErrRefusedHost: the address goes to this computer or a private network, where a list has no
// business sending the owner's device.
var ErrRefusedHost = errors.New("oneclick: the list's address is on this computer or a private network")

// ErrFailed: the list's server could not be reached or did not take the POST.
var ErrFailed = errors.New("oneclick: failed")

// errNotHTTPS: the address is no https one with a host and no credentials.
var errNotHTTPS = errors.New("oneclick: the list's address is not an https address")

// The waits and the most of an answer read.
const (
	timeout         = 15 * time.Second
	maxAnswer int64 = 64 << 10
)

// form is the one body RFC 8058 § 3.1 names.
const form = "List-Unsubscribe=One-Click"

// Client is the client a one-click POST goes through: httpx's, its connections refused to
// loopback, private, link-local and unspecified addresses after the name is resolved.
func Client() *http.Client {
	return httpx.New(httpx.Config{Dial: timeout, Header: timeout, Total: timeout, Control: refusePrivate})
}

// nat64 is RFC 6052's well-known NAT64 prefix.
var nat64 = netip.PrefixFrom(netip.AddrFrom16([16]byte{0, 0x64, 0xff, 0x9b}), 96)

// notPublic are the ranges no list should reach beside those netip names: "this network"
// (RFC 791), shared address space (RFC 6598, carrier NAT and Tailscale) and benchmarking (RFC 2544).
var notPublic = []netip.Prefix{
	netip.PrefixFrom(netip.AddrFrom4([4]byte{0, 0, 0, 0}), 8),
	netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64, 0, 0}), 10),
	netip.PrefixFrom(netip.AddrFrom4([4]byte{198, 18, 0, 0}), 15),
}

// refusePrivate refuses a connection to an address no list should reach.
func refusePrivate(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return ErrRefusedHost
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return ErrRefusedHost
	}
	ip = ip.Unmap()
	// An IPv4 address behind NAT64 (RFC 6052's well-known prefix) is judged as that address.
	if nat64.Contains(ip) {
		b := ip.As16()
		ip = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	}
	for _, p := range notPublic {
		if p.Contains(ip) {
			return ErrRefusedHost
		}
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return ErrRefusedHost
	}
	return nil
}

// Post leaves the list at target: a POST of List-Unsubscribe=One-Click as a form, no redirect
// followed, the answer's body read no further than 64 KiB; nil only for a 2xx.
func Post(ctx context.Context, h *http.Client, target string) error {
	return post(ctx, h, target, maxAnswer)
}

// post is Post reading no more than answerCap of the answer.
func post(ctx context.Context, h *http.Client, target string, answerCap int64) error {
	u, err := url.Parse(target)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil {
		return errNotHTTPS
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(form))
	if err != nil {
		return errNotHTTPS
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := httpx.NoRedirects(h).Do(req)
	if err != nil {
		if errors.Is(err, ErrRefusedHost) {
			return ErrRefusedHost
		}
		// The transport's error names the address, which is the sender's text: only that it failed.
		return fmt.Errorf("%w: the list's server could not be reached", ErrFailed)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, answerCap))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%w: it answered %d %s", ErrFailed, resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return nil
}
