// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/oauth"
	waiting "github.com/outwright/outwright-engine/fakes/wait"
)

// visit is the browser coming back to the redirect with q; the page's status and text, or an
// error when nothing listens.
func visit(redirect string, q url.Values) (int, string, error) {
	u, err := url.Parse(redirect)
	if err != nil {
		return 0, "", err
	}
	u.RawQuery = q.Encode()
	resp, err := http.Get(u.String())
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), nil
}

func listen(t *testing.T, state string, o oauth.LoopbackOptions) (string, func(context.Context) (string, error)) {
	t.Helper()
	redirect, wait, err := oauth.Loopback(context.Background(), state, o)
	if err != nil {
		t.Fatal(err)
	}
	return redirect, wait
}

func TestTheLoopbackListensOnThisComputerOnly(t *testing.T) {
	redirect, wait := listen(t, "s", oauth.LoopbackOptions{})
	defer wait(canceled())
	u, err := url.Parse(redirect)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.Port() == "0" || u.Path != "/" {
		t.Errorf("redirect = %s", redirect)
	}
}

// The listener takes no connection from another computer: on this computer's own network
// addresses (other than loopback) nothing answers on its port.
func TestTheLoopbackListenerIsOnLoopbackOnly(t *testing.T) {
	redirect, wait := listen(t, "s", oauth.LoopbackOptions{})
	defer wait(canceled())
	u, err := url.Parse(redirect)
	if err != nil {
		t.Fatal(err)
	}
	// This computer's own addresses on interfaces it reaches itself through (up, and not a tunnel's
	// point-to-point end): a dial there is answered at once, by the listener or by a refusal.
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	tried := 0
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.IsLoopback() || ipn.IP.IsLinkLocalUnicast() {
				continue
			}
			tried++
			c, err := net.DialTimeout("tcp", net.JoinHostPort(ipn.IP.String(), u.Port()), waiting.Limit)
			if err == nil {
				c.Close()
				t.Errorf("the listener answered on %s", ipn.IP)
			}
		}
	}
	if tried == 0 {
		t.Skip("this computer has no network address but loopback")
	}
	if c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", u.Port()), waiting.Limit); err != nil {
		t.Errorf("not on 127.0.0.1: %v", err)
	} else {
		c.Close()
	}
}

// A loopback whose registration names localhost comes back to localhost, on the same listener.
func TestTheLoopbackCanBeNamedLocalhost(t *testing.T) {
	redirect, wait := listen(t, "s", oauth.LoopbackOptions{Host: "localhost"})
	defer wait(canceled())
	if u, _ := url.Parse(redirect); u.Hostname() != "localhost" {
		t.Errorf("redirect = %s", redirect)
	}
	if _, _, err := oauth.Loopback(context.Background(), "s", oauth.LoopbackOptions{Host: "example.org"}); err == nil {
		t.Error("a redirect off this computer was made")
	}
}

func TestTheLoopbackTakesOneRedirectAndCloses(t *testing.T) {
	redirect, wait := listen(t, "the-state", oauth.LoopbackOptions{})
	status, page, err := visit(redirect, url.Values{"code": {"the-code"}, "state": {"the-state"}})
	if err != nil || status != 200 || page == "" {
		t.Fatalf("page %d, %v", status, err)
	}
	code, err := wait(context.Background())
	if err != nil || code != "the-code" {
		t.Fatalf("code %q, %v", code, err)
	}
	// A second redirect finds nothing listening.
	if _, _, err := visit(redirect, url.Values{"code": {"another"}, "state": {"the-state"}}); err == nil {
		t.Error("a second redirect was answered")
	}
}

// A second redirect while the first is not yet taken is told it is gone, and the wait answers
// the first one's code.
func TestASecondRedirectIsGone(t *testing.T) {
	redirect, wait := listen(t, "the-state", oauth.LoopbackOptions{})
	if status, _, err := visit(redirect, url.Values{"code": {"first"}, "state": {"the-state"}}); err != nil || status != 200 {
		t.Fatalf("first: %d, %v", status, err)
	}
	if status, _, err := visit(redirect, url.Values{"code": {"second"}, "state": {"the-state"}}); err != nil || status != http.StatusGone {
		t.Errorf("second: %d, %v", status, err)
	}
	if code, err := wait(context.Background()); err != nil || code != "first" {
		t.Errorf("code %q, %v", code, err)
	}
}

// Anything but the redirect (a favicon) is not the answer, and the wait goes on.
func TestOtherPathsAreNotTheRedirect(t *testing.T) {
	redirect, wait := listen(t, "the-state", oauth.LoopbackOptions{})
	resp, err := http.Get(strings.TrimSuffix(redirect, "/") + "/favicon.ico")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("favicon: %d", resp.StatusCode)
	}
	if _, _, err := visit(redirect, url.Values{"code": {"c"}, "state": {"the-state"}}); err != nil {
		t.Fatal(err)
	}
	if code, err := wait(context.Background()); err != nil || code != "c" {
		t.Fatalf("code %q, %v", code, err)
	}
}

// A request with another state is not the sign-in's: it is answered 400 and the wait goes on for
// the right one, so a stray or forged request cannot end the sign-in.
func TestAWrongStateIsRefusedAndTheWaitGoesOn(t *testing.T) {
	redirect, wait := listen(t, "the-state", oauth.LoopbackOptions{})
	for _, state := range []string{"someone-else", ""} {
		status, _, err := visit(redirect, url.Values{"code": {"stolen"}, "state": {state}})
		if err != nil || status != 400 {
			t.Fatalf("page %d, %v", status, err)
		}
	}
	if status, _, err := visit(redirect, url.Values{"code": {"c"}, "state": {"the-state"}}); err != nil || status != 200 {
		t.Fatalf("right state: %d, %v", status, err)
	}
	if code, err := wait(context.Background()); err != nil || code != "c" {
		t.Fatalf("code %q, %v", code, err)
	}
}

// Only wrong states until the timeout: the sign-in ends timed out. The timeout here has passed by
// the time the wait begins.
func TestOnlyWrongStatesTimeOut(t *testing.T) {
	redirect, wait := listen(t, "the-state", oauth.LoopbackOptions{Timeout: time.Nanosecond})
	if status, _, err := visit(redirect, url.Values{"code": {"stolen"}, "state": {"someone-else"}}); err != nil || status != 400 {
		t.Fatalf("page %d, %v", status, err)
	}
	if _, err := wait(waiting.Context(t)); !errors.Is(err, oauth.ErrTimedOut) {
		t.Fatalf("err = %v", err)
	}
}

func TestADeniedSignInIsRefused(t *testing.T) {
	redirect, wait := listen(t, "the-state", oauth.LoopbackOptions{})
	if _, _, err := visit(redirect, url.Values{"error": {"access_denied"}, "state": {"the-state"}}); err != nil {
		t.Fatal(err)
	}
	var e *oauth.Error
	if _, err := wait(context.Background()); !errors.As(err, &e) || e.Kind != oauth.KindRefused || e.Code != "access_denied" {
		t.Fatalf("err = %v", err)
	}
}

func TestNoRedirectInTimeEndsTheSignIn(t *testing.T) {
	redirect, wait := listen(t, "the-state", oauth.LoopbackOptions{Timeout: time.Nanosecond})
	if _, err := wait(waiting.Context(t)); !errors.Is(err, oauth.ErrTimedOut) {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := visit(redirect, url.Values{"code": {"c"}, "state": {"the-state"}}); err == nil {
		t.Error("the listener stayed open")
	}
}

func TestACancelledWaitEndsTheSignIn(t *testing.T) {
	redirect, wait := listen(t, "the-state", oauth.LoopbackOptions{})
	if _, err := wait(canceled()); !errors.Is(err, oauth.ErrCancelled) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := visit(redirect, url.Values{"code": {"c"}, "state": {"the-state"}}); err == nil {
		t.Error("the listener stayed open")
	}
}

// The listener goes with the context it was opened under, waited for or not.
func TestTheListenerClosesWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	redirect, _, err := oauth.Loopback(ctx, "s", oauth.LoopbackOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	waiting.Until(t, "the listener closes", func() bool {
		// Another path, which an open listener answers without taking it as the redirect.
		resp, err := http.Get(redirect + "favicon.ico")
		if err != nil {
			return true
		}
		resp.Body.Close()
		return false
	})
}

func canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}
