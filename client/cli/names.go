// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/outwright/outwright-engine/client/names"
	"github.com/outwright/outwright-engine/protocol"
)

// resolveNames turns the values of the params that name an account, a folder, a calendar or an
// address book into ids (names.Resolver); a name that matches nothing, or more than one, is an
// error that says so, under the command's path.
func resolveNames(ctx context.Context, conn Conn, cat protocol.Catalog, at found, params map[string]string) error {
	if at.cmd == nil {
		return nil
	}
	r := names.Resolver{Run: conn, Available: func(name string) bool { return available(cat, name) },
		AccountHint: "add --account to say which", Numbers: true, Things: true}
	if err := r.Resolve(ctx, *at.cmd, params); err != nil {
		if e := (*names.Error)(nil); errors.As(err, &e) {
			return fmt.Errorf("%s: %s", at.path, e.Msg)
		}
		return err
	}
	return nil
}
