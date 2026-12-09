// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

/*
#cgo LDFLAGS: -framework CoreFoundation
#include <CoreFoundation/CoreFoundation.h>
#include <stdlib.h>

// ow_alert_show puts up a caution alert owned by this process, Deny as the default button so a
// stray Return never allows anything.
static CFUserNotificationRef ow_alert_show(const char *title, const char *text) {
	CFStringRef t = CFStringCreateWithCString(NULL, title, kCFStringEncodingUTF8);
	CFStringRef m = CFStringCreateWithCString(NULL, text, kCFStringEncodingUTF8);
	if (t == NULL || m == NULL) {
		if (t) CFRelease(t);
		if (m) CFRelease(m);
		return NULL;
	}
	const void *keys[] = {kCFUserNotificationAlertHeaderKey, kCFUserNotificationAlertMessageKey,
		kCFUserNotificationDefaultButtonTitleKey, kCFUserNotificationAlternateButtonTitleKey};
	const void *values[] = {t, m, CFSTR("Deny"), CFSTR("Allow")};
	CFDictionaryRef d = CFDictionaryCreate(NULL, keys, values, 4, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFRelease(t);
	CFRelease(m);
	if (d == NULL) return NULL;
	SInt32 err = 0;
	CFUserNotificationRef n = CFUserNotificationCreate(NULL, 0, kCFUserNotificationCautionAlertLevel, &err, d);
	CFRelease(d);
	return err == 0 ? n : NULL;
}

// ow_alert_wait blocks until the alert is answered or cancelled: 1 for Allow, 0 otherwise.
static int ow_alert_wait(CFUserNotificationRef n) {
	CFOptionFlags flags = 0;
	if (CFUserNotificationReceiveResponse(n, 0, &flags) != 0) return 0;
	return (flags & 0x3) == kCFUserNotificationAlternateResponse;
}

static void ow_alert_cancel(CFUserNotificationRef n) { CFUserNotificationCancel(n); }
static void ow_alert_release(CFUserNotificationRef n) { CFRelease(n); }
*/
import "C"

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"unsafe"
)

// Alert asks the owner in a system alert owned by the daemon's own process.
type Alert struct{}

// Confirm shows the alert with Allow and Deny and answers whether the owner allowed. It is taken
// down and answers false when ctx ends.
func (Alert) Confirm(ctx context.Context, title, text string, report []string) (bool, error) {
	ct := C.CString(clean(title))
	cm := C.CString(alertMessage(text, report))
	defer C.free(unsafe.Pointer(ct))
	defer C.free(unsafe.Pointer(cm))
	n := C.ow_alert_show(ct, cm)
	if n == 0 {
		return false, errors.New("darwin: the alert could not be shown")
	}
	defer C.ow_alert_release(n)
	answer := make(chan bool, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		answer <- C.ow_alert_wait(n) == 1
	}()
	select {
	case ok := <-answer:
		return ok, nil
	case <-ctx.Done():
		C.ow_alert_cancel(n)
		<-answer
		return false, nil
	}
}

// alertMessage is the alert's text: what will happen, then the report, one line each.
func alertMessage(text string, report []string) string {
	lines := []string{clean(text)}
	if len(report) > 0 {
		lines = append(lines, "")
		for _, l := range report {
			lines = append(lines, clean(l))
		}
	}
	return strings.Join(lines, "\n")
}

func clean(s string) string { return strings.ReplaceAll(s, "\x00", "") }
