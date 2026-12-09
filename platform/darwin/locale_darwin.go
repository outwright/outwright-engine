// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

/*
#cgo LDFLAGS: -framework CoreFoundation
#include <CoreFoundation/CoreFoundation.h>

// ow_locale writes the current locale's identifier ("sv_SE", "en_GB@calendar=…") into buf: 1 when
// it fits, 0 otherwise.
static int ow_locale(char *buf, CFIndex size) {
	CFLocaleRef l = CFLocaleCopyCurrent();
	if (l == NULL) return 0;
	CFStringRef id = CFLocaleGetIdentifier(l);
	Boolean ok = id != NULL && CFStringGetCString(id, buf, size, kCFStringEncodingUTF8);
	CFRelease(l);
	return ok ? 1 : 0;
}
*/
import "C"

import (
	"strings"
	"unsafe"
)

// Locale is the Mac's current locale (CFLocaleCopyCurrent), the one the owner chose in System
// Settings.
type Locale struct{}

// Locale is the current locale in BCP 47: "sv_SE" as "sv-SE", its keywords ("@calendar=…") left
// off; "" when it can't be read.
func (Locale) Locale() string {
	var buf [256]C.char
	if C.ow_locale(&buf[0], C.CFIndex(len(buf))) == 0 {
		return ""
	}
	id := C.GoString((*C.char)(unsafe.Pointer(&buf[0])))
	id, _, _ = strings.Cut(id, "@")
	return strings.ReplaceAll(id, "_", "-")
}
