// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

/*
#include <stdlib.h>
#include "notify_darwin.h"
#include "browser_darwin.h"
*/
import "C"

import (
	"encoding/json"
	"net/url"
	"os"
	"runtime"
	"unsafe"
)

// AskNotifications is the one argument with which the daemon's bundle only asks the owner to allow
// its notices, and quits: the app opens the bundle so (through LaunchServices, the only start that
// macOS shows the prompt for), while the daemon itself runs as the app started it.
const AskNotifications = "--ask-notifications"

// The daemon's main thread runs the system's run loop (Main), on which the notification centre and
// the workspace answer; the main goroutine stays on it.
func init() { runtime.LockOSThread() }

// Main runs the daemon (run, its exit code) beside the main thread's run loop, with clicks on its
// notices opening the app. Started with AskNotifications alone, it asks and quits instead: 0 when
// notices are allowed, 1 when not.
func Main(run func() int) {
	if asking(os.Args) {
		os.Exit(askOnce())
	}
	if inAppBundle() {
		C.ow_notify_listen()
	}
	go func() { os.Exit(run()) }()
	C.ow_run_main()
}

func asking(args []string) bool { return len(args) == 2 && args[1] == AskNotifications }

func askOnce() int {
	if !inAppBundle() {
		return 1
	}
	var code C.long
	if C.ow_notify_authorize(&code) == 1 {
		return 0
	}
	return 1
}

//export goNoticeClicked
func goNoticeClicked(info *C.char) {
	var fields map[string]any
	if json.Unmarshal([]byte(C.GoString(info)), &fields) != nil {
		return
	}
	strings := map[string]string{}
	for k, v := range fields {
		if s, ok := v.(string); ok {
			strings[k] = s
		}
	}
	link, ok := clickURL(strings)
	if !ok {
		return
	}
	cl := C.CString(link)
	defer C.free(unsafe.Pointer(cl))
	C.ow_browser_open(cl)
}

// clickURL is the app's own link a click on a notice opens: a reminder's event, else a new-mail
// notice's message (its account's Inbox for the summary); none for a notice naming no account.
func clickURL(info map[string]string) (string, bool) {
	account := info["account"]
	if account == "" {
		return "", false
	}
	q := url.Values{"account": {account}}
	host := "message"
	if event := info["event"]; event != "" {
		host = "event"
		q.Set("event", event)
		for _, k := range []string{"calendar", "occurrence"} {
			if v := info[k]; v != "" {
				q.Set(k, v)
			}
		}
	} else if message := info["message"]; message != "" {
		q.Set("message", message)
	}
	return (&url.URL{Scheme: "outwright", Host: host, RawQuery: q.Encode()}).String(), true
}
