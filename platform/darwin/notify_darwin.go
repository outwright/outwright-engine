// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

/*
#cgo LDFLAGS: -framework Foundation -framework AppKit -framework AudioToolbox -framework UserNotifications
#include <stdlib.h>
#include "notify_darwin.h"
*/
import "C"

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"sync"
	"time"
	"unsafe"

	"github.com/outwright/outwright-engine/platform"
)

// Notifier shows reminders and new mail as the Mac's notifications (UserNotifications), once the
// owner allows them: in the prompt the app has the daemon's bundle show (AskNotifications), or in
// System Settings. A daemon outside an app bundle (a test, an unsigned build) has no notification
// centre, and every notice fails with platform.ErrNoNotifications.
type Notifier struct {
	now func() time.Time

	mu sync.Mutex
	// allowed is set once notices may be shown; until then each asks again.
	allowed bool
	// quiet is whether a reminder firing at a time comes quietly (Do Not Disturb); nil never.
	quiet func(at time.Time) bool
}

// NewNotifier is the Mac's notifications.
func NewNotifier() *Notifier { return &Notifier{now: time.Now} }

// NotifyError is the notification centre's refusal, by its error code.
type NotifyError struct{ Code int }

func (e *NotifyError) Error() string {
	return fmt.Sprintf("darwin: notification refused, code %d", e.Code)
}

// Schedule shows title and body at at (in a second when at has passed), in place of anything
// scheduled under id; quietly when Do Not Disturb holds now and at its firing.
func (n *Notifier) Schedule(id string, at time.Time, title, body string, info map[string]string) error {
	if err := n.ready(); err != nil {
		return err
	}
	now := n.now()
	n.mu.Lock()
	quiet := n.quiet
	n.mu.Unlock()
	return post(id, title, body, "", info, triggerSeconds(at, now), true, quietAt(quiet, now, at))
}

// QuietWhen makes reminders come quietly while quiet holds, now and at their firing.
func (n *Notifier) QuietWhen(quiet func(at time.Time) bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.quiet = quiet
}

// Announce shows the new-mail notices at once, in order, the last with the sound.
func (n *Notifier) Announce(notices []platform.Notice) error {
	if err := n.ready(); err != nil {
		return err
	}
	for i, x := range notices {
		if err := post(x.ID, x.Title, x.Body, x.Thread, x.Info, 0, i == len(notices)-1, false); err != nil {
			return err
		}
	}
	return nil
}

// Chime plays the owner's alert sound once.
func (n *Notifier) Chime() { C.ow_notify_chime() }

// AppInFront is whether the app in front is the one whose Contents/Helpers holds this daemon.
func (n *Notifier) AppInFront() bool {
	own := C.ow_main_bundle_path()
	defer C.free(unsafe.Pointer(own))
	app, ok := appOf(C.GoString(own))
	if !ok {
		return false
	}
	front := C.ow_front_app_path()
	if front == nil {
		return false
	}
	defer C.free(unsafe.Pointer(front))
	return C.GoString(front) == app
}

// Allowed is whether the owner allows this daemon's notices.
func (n *Notifier) Allowed() bool { return inAppBundle() && C.ow_notify_allowed() == 1 }

// post shows one notice under id in seconds (at once for 0), grouped under thread.
func post(id, title, body, thread string, info map[string]string, seconds float64, sound, passive bool) error {
	data, err := json.Marshal(info)
	if err != nil || info == nil {
		data = []byte("{}")
	}
	cid, ct, cb, cth, ci := C.CString(clean(id)), C.CString(clean(title)), C.CString(clean(body)), C.CString(clean(thread)),
		C.CString(string(data))
	defer C.free(unsafe.Pointer(cid))
	defer C.free(unsafe.Pointer(ct))
	defer C.free(unsafe.Pointer(cb))
	defer C.free(unsafe.Pointer(cth))
	defer C.free(unsafe.Pointer(ci))
	if code := C.ow_notify_add(cid, ct, cb, cth, ci, C.double(seconds), flag(sound), flag(passive)); code != 0 {
		return &NotifyError{Code: int(code)}
	}
	return nil
}

func flag(on bool) C.int {
	if on {
		return 1
	}
	return 0
}

// quietAt is whether a reminder firing at fire comes quietly: Do Not Disturb holds now and then.
func quietAt(quiet func(at time.Time) bool, now, fire time.Time) bool {
	return quiet != nil && quiet(now) && quiet(fire)
}

// appOf is the app whose Contents/Helpers holds the bundle at path; none for a bundle elsewhere.
func appOf(path string) (string, bool) {
	helpers := filepath.Dir(path)
	contents := filepath.Dir(helpers)
	app := filepath.Dir(contents)
	if path == "" || filepath.Base(helpers) != "Helpers" || filepath.Base(contents) != "Contents" || filepath.Ext(app) != ".app" {
		return "", false
	}
	return app, true
}

// Withdraw takes what is under id away, pending or shown. Outside an app bundle nothing was
// scheduled.
func (n *Notifier) Withdraw(id string) error {
	if !inAppBundle() {
		return nil
	}
	cid := C.CString(clean(id))
	defer C.free(unsafe.Pointer(cid))
	C.ow_notify_remove(cid)
	return nil
}

// ready is why nothing can be shown, nil when notices can be. The running daemon never asks for
// permission itself: started by the app, not by LaunchServices, it gets no prompt, and a refusal
// could take the place of the owner's answer. It only reads whether notices are allowed (the
// owner's answer to the prompt the app has the daemon's bundle show, AskNotifications, or System
// Settings), again at each notice until they are.
func (n *Notifier) ready() error {
	if !inAppBundle() {
		return fmt.Errorf("%w: not an app bundle", platform.ErrNoNotifications)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.allowed {
		return nil
	}
	if C.ow_notify_allowed() != 1 {
		return fmt.Errorf("%w: not allowed", platform.ErrNoNotifications)
	}
	n.allowed = true
	return nil
}

// inAppBundle is whether the process is an app bundle the notification centre serves: its main
// bundle, the one the centre asks, has an identifier. A daemon started through the app's link is
// one once it has started itself again in its own bundle (OwnBundle).
var inAppBundle = sync.OnceValue(mainBundleServed)

// executableBundle is the app bundle the executable at exe is (…/Name.app/Contents/MacOS/exe),
// once links are followed; none for a bare executable.
func executableBundle(exe string) (string, bool) {
	if exe == "" {
		return "", false
	}
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", false
	}
	macOS := filepath.Dir(real)
	contents := filepath.Dir(macOS)
	bundle := filepath.Dir(contents)
	if filepath.Base(macOS) != "MacOS" || filepath.Base(contents) != "Contents" || filepath.Ext(bundle) != ".app" {
		return "", false
	}
	return bundle, true
}

// bundleServed is whether the bundle at path has an identifier, without which the notification
// centre has none for it (asked anyway, it throws).
func bundleServed(path string) bool {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	return C.ow_notify_available(cpath) == 1
}

// triggerSeconds is how long from now until at, in seconds: at least one.
func triggerSeconds(at, now time.Time) float64 {
	return math.Max(1, at.Sub(now).Seconds())
}
