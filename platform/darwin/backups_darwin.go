// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

/*
#cgo LDFLAGS: -framework CoreFoundation
#include <CoreFoundation/CoreFoundation.h>
#include <stdlib.h>
#include <string.h>

// ow_backup_exclude keeps the folder at path out of backups: 1 when done, 0 otherwise.
static int ow_backup_exclude(const char *path) {
	CFURLRef url = CFURLCreateFromFileSystemRepresentation(NULL, (const UInt8 *)path, (CFIndex)strlen(path), true);
	if (url == NULL) return 0;
	Boolean ok = CFURLSetResourcePropertyForKey(url, kCFURLIsExcludedFromBackupKey, kCFBooleanTrue, NULL);
	CFRelease(url);
	return ok ? 1 : 0;
}

// ow_backup_excluded answers 1 when the folder at path is kept out of backups, 0 when it is
// not, -1 when that can't be read.
static int ow_backup_excluded(const char *path) {
	CFURLRef url = CFURLCreateFromFileSystemRepresentation(NULL, (const UInt8 *)path, (CFIndex)strlen(path), true);
	if (url == NULL) return -1;
	CFBooleanRef value = NULL;
	Boolean ok = CFURLCopyResourcePropertyForKey(url, kCFURLIsExcludedFromBackupKey, &value, NULL);
	CFRelease(url);
	if (!ok || value == NULL) return -1;
	int excluded = CFBooleanGetValue(value) ? 1 : 0;
	CFRelease(value);
	return excluded;
}
*/
import "C"

import (
	"errors"
	"os"
	"unsafe"
)

// Backups keeps a folder out of Time Machine's backups (kCFURLIsExcludedFromBackupKey, the
// exclusion that travels with the folder).
type Backups struct{}

// Exclude keeps dir, and all it holds, out of the backups.
func (Backups) Exclude(dir string) error {
	// The property is set on a missing folder too, so it is looked at first.
	if info, err := os.Stat(dir); err != nil {
		return err
	} else if !info.IsDir() {
		return errNotFolder
	}
	path := C.CString(dir)
	defer C.free(unsafe.Pointer(path))
	if C.ow_backup_exclude(path) == 0 {
		return errBackupExclude
	}
	return nil
}

var (
	errNotFolder     = errors.New("darwin: not a folder to keep out of backups")
	errBackupExclude = errors.New("darwin: the folder could not be kept out of backups")
	errBackupRead    = errors.New("darwin: the folder's backup exclusion can't be read")
)

// excluded is whether dir is kept out of the backups.
func excluded(dir string) (bool, error) {
	path := C.CString(dir)
	defer C.free(unsafe.Pointer(path))
	switch C.ow_backup_excluded(path) {
	case 1:
		return true, nil
	case 0:
		return false, nil
	}
	return false, errBackupRead
}
