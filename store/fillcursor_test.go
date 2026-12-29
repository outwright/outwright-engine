// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

// exec runs a statement on the store's database as is, for a test.
func (f *fixture) exec(query string, args ...any) error {
	_, err := f.s.db.ExecContext(ctx, query, args...)
	return err
}
