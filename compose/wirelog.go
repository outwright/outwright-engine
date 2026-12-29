// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"sync/atomic"

	"github.com/outwright/outwright-engine/adapters/wiretime"
)

// wireOwner is the engine whose log tells the requests to servers: the one started last in this
// process (the daemon and the phone run one).
var wireOwner atomic.Pointer[Engine]

// observeWire makes e's log tell each request to a server, as "wire" with its protocol, verb,
// server, time in microseconds, whether it failed and a failed HTTP answer's status (never what it
// was about; wiretime).
func observeWire(e *Engine) {
	log := e.log
	wireOwner.Store(e)
	wiretime.SetObserver(func(r wiretime.Request) {
		if r.Failed && r.Status != 0 {
			log.Info("wire", "proto", r.Protocol, "op", r.Op, "server", r.Server,
				"at", r.Started.UnixMicro(), "us", r.Took.Microseconds(), "failed", r.Failed, "status", r.Status)
			return
		}
		log.Info("wire", "proto", r.Protocol, "op", r.Op, "server", r.Server,
			"at", r.Started.UnixMicro(), "us", r.Took.Microseconds(), "failed", r.Failed)
	})
}

// unobserveWire stops the telling when e is the engine that tells.
func unobserveWire(e *Engine) {
	if wireOwner.CompareAndSwap(e, nil) {
		wiretime.SetObserver(nil)
	}
}
