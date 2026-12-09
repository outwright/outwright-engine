// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"errors"
	"net"
	"time"
)

// Dial is the device that scans the code connecting to the other at host and port, as found
// through platform.Neighbours: ErrConnectionLost at once when refused or unreachable, ErrTimedOut
// when the attempt hangs past within or ctx's deadline.
func Dial(ctx context.Context, host string, port int, within time.Duration) (Stream, error) {
	if port < 1 || port > 65535 || host == "" {
		return nil, ErrMalformed
	}
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", hostPort(host, port))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ErrTimedOut
		}
		return nil, ErrConnectionLost
	}
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		_ = conn.Close()
		return nil, ErrConnectionLost
	}
	return tcp, nil
}
