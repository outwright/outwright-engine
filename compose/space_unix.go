// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose

import (
	"math"

	"golang.org/x/sys/unix"
)

// freeSpace is the bytes free to this process on the disk path is on.
func freeSpace(path string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return bytesOf(uint64(st.Bavail), uint64(st.Bsize)), nil
}

// bytesOf is blocks of size bytes each, held at the largest int64.
func bytesOf(blocks, size uint64) int64 {
	if size == 0 {
		return 0
	}
	if blocks > uint64(math.MaxInt64)/size {
		return math.MaxInt64
	}
	return int64(blocks * size)
}
