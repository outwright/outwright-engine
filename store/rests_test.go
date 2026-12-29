// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"testing"
)

// withBulkPage makes one page of a rest's read n rows for the test.
func withBulkPage(t *testing.T, n int) {
	t.Helper()
	was := bulkPage
	bulkPage = n
	t.Cleanup(func() { bulkPage = was })
}
