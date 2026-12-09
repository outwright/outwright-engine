// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// The default browser through NSWorkspace. Manual reference counting: every object here is
// autoreleased within its call's pool.

#import <AppKit/AppKit.h>
#include "browser_darwin.h"

int ow_browser_open(const char *url) {
	@autoreleasepool {
		NSString *text = [NSString stringWithUTF8String:url];
		if (text == nil) return 0;
		NSURL *target = [NSURL URLWithString:text];
		if (target == nil) return 0;
		return [[NSWorkspace sharedWorkspace] openURL:target] ? 1 : 0;
	}
}
