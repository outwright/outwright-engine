// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

/*
#cgo LDFLAGS: -framework AppKit
#include <stdlib.h>
#include "browser_darwin.h"
*/
import "C"

import (
	"context"
	"errors"
	"unsafe"

	"github.com/outwright/outwright-engine/platform"
)

// Browser opens pages in the owner's default browser, through NSWorkspace.
type Browser struct{}

// NewBrowser is the Mac's default browser.
func NewBrowser() Browser { return Browser{} }

// ErrBrowserRefused is a page the system would not open: no default browser, or no session to
// show it in.
var ErrBrowserRefused = errors.New("darwin: the browser did not open the page")

// Open hands url to the default browser; only https, and http to this computer, are opened.
func (Browser) Open(ctx context.Context, url string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := platform.CheckWebAddress(url); err != nil {
		return err
	}
	c := C.CString(url)
	defer C.free(unsafe.Pointer(c))
	if C.ow_browser_open(c) != 1 {
		return ErrBrowserRefused
	}
	return nil
}
