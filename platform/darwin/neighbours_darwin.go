// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

/*
#include <stdlib.h>
#include "neighbours_darwin.h"
*/
import "C"

import (
	"context"
	"fmt"
	"runtime/cgo"
	"strings"
	"time"
	"unsafe"

	"github.com/outwright/outwright-engine/platform"
)

// Neighbours finds the other device of a setup move through the Mac's DNS-SD (the dns_sd API of
// mDNSResponder), peer-to-peer links included.
type Neighbours struct{}

// DNSSDError is mDNSResponder's refusal, by its error code (dns_sd.h).
type DNSSDError struct{ Code int }

func (e *DNSSDError) Error() string { return fmt.Sprintf("darwin: DNS-SD error %d", e.Code) }

// poll is how long one wait for a reply lasts before the context is looked at again.
const poll = 200

// registration is the state the register reply reaches the Go side through.
type registration struct {
	replied bool
	code    int32
}

//export owNeighboursRegistered
func owNeighboursRegistered(h C.uintptr_t, code C.DNSServiceErrorType) {
	r, ok := cgo.Handle(h).Value().(*registration)
	if !ok {
		return
	}
	r.replied, r.code = true, int32(code)
}

// Advertise announces name with port under platform.SetupService until ctx ends.
func (Neighbours) Advertise(ctx context.Context, name string, port int) error {
	if name == "" || len(name) > 63 || strings.ContainsRune(name, 0) || port < 1 || port > 65535 {
		return &DNSSDError{Code: int(C.kDNSServiceErr_BadParam)}
	}
	cname, ctype := C.CString(name), C.CString(platform.SetupService)
	defer C.free(unsafe.Pointer(cname))
	defer C.free(unsafe.Pointer(ctype))
	state := &registration{}
	h := cgo.NewHandle(state)
	var ref C.DNSServiceRef
	if code := C.ow_dnssd_register(&ref, cname, ctype, C.uint16_t(port), C.uintptr_t(h)); code != 0 {
		h.Delete()
		return &DNSSDError{Code: int(code)}
	}
	// The reply says whether the name is up; it comes within moments.
	deadline := time.Now().Add(10 * time.Second)
	for !state.replied && ctx.Err() == nil && time.Now().Before(deadline) {
		if code := C.ow_dnssd_process(ref, poll); code < 0 {
			state.replied, state.code = true, int32(code)
		}
	}
	if !state.replied || state.code != 0 || ctx.Err() != nil {
		C.DNSServiceRefDeallocate(ref)
		h.Delete()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !state.replied {
			return &DNSSDError{Code: int(C.kDNSServiceErr_Timeout)}
		}
		return &DNSSDError{Code: int(state.code)}
	}
	go func() {
		for ctx.Err() == nil {
			if C.ow_dnssd_process(ref, poll) < 0 {
				break
			}
		}
		<-ctx.Done()
		C.DNSServiceRefDeallocate(ref)
		h.Delete()
	}()
	return nil
}

// browsing is the state a browse's replies reach the Go side through. Replies come only while
// ow_dnssd_process runs on the browse's own goroutine, so nothing here is shared.
type browsing struct {
	service string
	// found is each instance named service, to be resolved.
	found []instance
	// resolved is each host and port to hand on.
	resolved []platform.Neighbour
	failed   bool
	// decided, when set (by a test), is told each instance announced and whether it was taken.
	decided func(name string, taken bool)
}

type instance struct {
	iface              uint32
	name, kind, domain string
}

//export owNeighboursBrowsed
func owNeighboursBrowsed(h C.uintptr_t, added C.bool, iface C.uint32_t, code C.DNSServiceErrorType, name, kind, domain *C.char) {
	b, ok := cgo.Handle(h).Value().(*browsing)
	if !ok {
		return
	}
	if code != 0 {
		b.failed = true
		return
	}
	if !added {
		return
	}
	taken := C.GoString(name) == b.service
	if taken {
		b.found = append(b.found, instance{iface: uint32(iface), name: C.GoString(name), kind: C.GoString(kind),
			domain: C.GoString(domain)})
	}
	if b.decided != nil {
		b.decided(C.GoString(name), taken)
	}
}

//export owNeighboursResolved
func owNeighboursResolved(h C.uintptr_t, code C.DNSServiceErrorType, host *C.char, port C.uint16_t) {
	b, ok := cgo.Handle(h).Value().(*browsing)
	if !ok || code != 0 {
		return
	}
	b.resolved = append(b.resolved, platform.Neighbour{Name: b.service, Host: C.GoString(host), Port: int(port)})
}

// Browse finds what is announced under service, each host and port once, until ctx ends.
func (Neighbours) Browse(ctx context.Context, service string) (<-chan platform.Neighbour, error) {
	return browse(ctx, service, nil)
}

// browse is Browse, telling decided (when not nil) each instance announced and whether it was
// taken, from the browse's own goroutine.
func browse(ctx context.Context, service string, decided func(name string, taken bool)) (<-chan platform.Neighbour, error) {
	var conn C.DNSServiceRef
	if code := C.DNSServiceCreateConnection(&conn); code != 0 {
		return nil, &DNSSDError{Code: int(code)}
	}
	state := &browsing{service: service, decided: decided}
	h := cgo.NewHandle(state)
	ctype := C.CString(platform.SetupService)
	defer C.free(unsafe.Pointer(ctype))
	browse := conn
	if code := C.ow_dnssd_browse(&browse, ctype, C.uintptr_t(h)); code != 0 {
		C.DNSServiceRefDeallocate(conn)
		h.Delete()
		return nil, &DNSSDError{Code: int(code)}
	}
	found := make(chan platform.Neighbour)
	go func() {
		defer close(found)
		var resolves []C.DNSServiceRef
		defer func() {
			for _, r := range resolves {
				C.DNSServiceRefDeallocate(r)
			}
			C.DNSServiceRefDeallocate(browse)
			C.DNSServiceRefDeallocate(conn)
			h.Delete()
		}()
		seen := map[platform.Neighbour]bool{}
		for ctx.Err() == nil && !state.failed {
			if C.ow_dnssd_process(conn, poll) < 0 {
				return
			}
			for _, in := range state.found {
				if r := resolve(conn, in, h); r != nil {
					resolves = append(resolves, r)
				}
			}
			state.found = nil
			pending := state.resolved
			state.resolved = nil
			for _, n := range pending {
				if seen[n] {
					continue
				}
				seen[n] = true
				select {
				case found <- n:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return found, nil
}

// resolve starts resolving in on the shared connection; a nil ref is one that did not start.
func resolve(conn C.DNSServiceRef, in instance, h cgo.Handle) C.DNSServiceRef {
	name, kind, domain := C.CString(in.name), C.CString(in.kind), C.CString(in.domain)
	defer C.free(unsafe.Pointer(name))
	defer C.free(unsafe.Pointer(kind))
	defer C.free(unsafe.Pointer(domain))
	ref := conn
	if C.ow_dnssd_resolve(&ref, C.uint32_t(in.iface), name, kind, domain, C.uintptr_t(h)) != 0 {
		return nil
	}
	return ref
}
