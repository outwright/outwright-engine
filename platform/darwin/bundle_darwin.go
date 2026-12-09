// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

/*
#cgo LDFLAGS: -framework Foundation
#include <stdlib.h>
#include "notify_darwin.h"
*/
import "C"

import (
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

// OwnBundle is called first thing by a daemon's main. The app and the command line start the
// daemon through Contents/Helpers/outwrightd, a link into its own bundle; started that way the
// process's main bundle is the folder the link is in, which has no identifier, and the
// notification centre refuses it. The daemon then starts itself again, the same process with the
// same arguments and environment, through the link's target, so its main bundle is its own. A
// daemon in no bundle, or already in its own, runs on as it is; so does one the system will not
// start again (it then has no notifications, as before).
func OwnBundle() {
	if mainBundleServed() {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	real, err := filepath.EvalSymlinks(exe)
	if err != nil || real == exe {
		return
	}
	bundle, ok := executableBundle(real)
	if !ok || !bundleServed(bundle) {
		return
	}
	// The target is fully resolved, so the daemon started again finds nothing to follow and runs on.
	_ = syscall.Exec(real, os.Args, os.Environ())
}

// mainBundleIdentifier is the process's main bundle's identifier, empty for none.
func mainBundleIdentifier() string {
	id := C.ow_main_bundle_identifier()
	if id == nil {
		return ""
	}
	defer C.free(unsafe.Pointer(id))
	return C.GoString(id)
}

// mainBundleServed is whether the notification centre serves the process: its main bundle, which
// is the one the centre asks, is an app bundle with an identifier.
func mainBundleServed() bool { return C.ow_main_bundle_served() == 1 }
