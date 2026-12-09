// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package sample

import (
	"context"
	clock "time"
)

func sample() {
	clock.Sleep(clock.Millisecond)
	<-clock.After(clock.Second)
	clock.NewTimer(clock.Second)
	clock.NewTicker(clock.Second)
	clock.Tick(clock.Second)
	clock.AfterFunc(clock.Second, func() {})
	context.WithTimeout(context.Background(), clock.Second)
}
