// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// The reminders and new-mail notices through UserNotifications. Manual reference counting: every object here is
// autoreleased within its call's pool.

#import <Foundation/Foundation.h>
#import <AppKit/AppKit.h>
#import <AudioToolbox/AudioToolbox.h>
#import <UserNotifications/UserNotifications.h>
#include "notify_darwin.h"

// How long an answer from the notification centre is waited for: the owner's answer to the
// permission request, or the centre's to an add.
static const int64_t ow_authorize_wait = 600 * NSEC_PER_SEC;
static const int64_t ow_add_wait = 30 * NSEC_PER_SEC;

int ow_notify_available(const char *path) {
	@autoreleasepool {
		NSString *where = [NSString stringWithUTF8String:path];
		NSBundle *bundle = where != nil ? [NSBundle bundleWithPath:where] : nil;
		return bundle != nil && bundle.bundleIdentifier != nil && [bundle.bundlePath.pathExtension isEqualToString:@"app"];
	}
}

char *ow_main_bundle_identifier(void) {
	@autoreleasepool {
		NSString *id = [NSBundle mainBundle].bundleIdentifier;
		return id != nil ? strdup(id.UTF8String) : NULL;
	}
}

int ow_main_bundle_served(void) {
	@autoreleasepool {
		NSBundle *bundle = [NSBundle mainBundle];
		return bundle.bundleIdentifier != nil && [bundle.bundlePath.pathExtension isEqualToString:@"app"];
	}
}

int ow_notify_authorize(long *code) {
	@autoreleasepool {
		__block int allowed = -1;
		__block long failure = 0;
		dispatch_semaphore_t answered = dispatch_semaphore_create(0);
		UNUserNotificationCenter *center = [UNUserNotificationCenter currentNotificationCenter];
		[center requestAuthorizationWithOptions:(UNAuthorizationOptionAlert | UNAuthorizationOptionSound)
		                      completionHandler:^(BOOL granted, NSError *error) {
			allowed = granted ? 1 : 0;
			failure = error != nil ? (long)error.code : 0;
			dispatch_semaphore_signal(answered);
		}];
		long waited = dispatch_semaphore_wait(answered, dispatch_time(DISPATCH_TIME_NOW, ow_authorize_wait));
		dispatch_release(answered);
		*code = failure;
		return waited == 0 ? allowed : -1;
	}
}

long ow_notify_add(const char *id, const char *title, const char *body, const char *thread, const char *info,
	double seconds, int sound, int passive) {
	@autoreleasepool {
		UNMutableNotificationContent *content = [[[UNMutableNotificationContent alloc] init] autorelease];
		content.title = [NSString stringWithUTF8String:title] ?: @"";
		content.body = [NSString stringWithUTF8String:body] ?: @"";
		NSString *group = [NSString stringWithUTF8String:thread];
		if (group.length > 0) content.threadIdentifier = group;
		// What a click needs, as the notification's user info: a JSON object of strings, or nothing.
		NSData *data = [NSData dataWithBytes:info length:strlen(info)];
		NSObject *object = data != nil ? [NSJSONSerialization JSONObjectWithData:data options:0 error:nil] : nil;
		if ([object isKindOfClass:[NSDictionary class]]) content.userInfo = (NSDictionary *)object;
		if (sound) content.sound = [UNNotificationSound defaultSound];
		if (passive) content.interruptionLevel = UNNotificationInterruptionLevelPassive;
		// Exact in absolute time: a trigger on wall components can fire an hour early in the hour a
		// fall-back repeats. The set is planned again after every sync and day change.
		UNTimeIntervalNotificationTrigger *trigger = seconds > 0
			? [UNTimeIntervalNotificationTrigger triggerWithTimeInterval:(seconds < 1 ? 1 : seconds) repeats:NO]
			: nil;
		NSString *identifier = [NSString stringWithUTF8String:id];
		if (identifier == nil) return -2;
		UNNotificationRequest *request = [UNNotificationRequest requestWithIdentifier:identifier content:content trigger:trigger];
		__block long failure = -1;
		dispatch_semaphore_t added = dispatch_semaphore_create(0);
		[[UNUserNotificationCenter currentNotificationCenter] addNotificationRequest:request withCompletionHandler:^(NSError *error) {
			failure = error != nil ? (long)error.code : 0;
			dispatch_semaphore_signal(added);
		}];
		long waited = dispatch_semaphore_wait(added, dispatch_time(DISPATCH_TIME_NOW, ow_add_wait));
		dispatch_release(added);
		return waited == 0 ? failure : -1;
	}
}

int ow_notify_allowed(void) {
	@autoreleasepool {
		__block int allowed = 0;
		dispatch_semaphore_t answered = dispatch_semaphore_create(0);
		[[UNUserNotificationCenter currentNotificationCenter] getNotificationSettingsWithCompletionHandler:^(UNNotificationSettings *settings) {
			allowed = settings.authorizationStatus == UNAuthorizationStatusAuthorized
				|| settings.authorizationStatus == UNAuthorizationStatusProvisional;
			dispatch_semaphore_signal(answered);
		}];
		long waited = dispatch_semaphore_wait(answered, dispatch_time(DISPATCH_TIME_NOW, ow_add_wait));
		dispatch_release(answered);
		return waited == 0 ? allowed : 0;
	}
}

void ow_notify_chime(void) {
	AudioServicesPlayAlertSound(kSystemSoundID_UserPreferredAlert);
}

char *ow_front_app_path(void) {
	@autoreleasepool {
		NSString *path = [NSWorkspace sharedWorkspace].frontmostApplication.bundleURL.path;
		return path != nil ? strdup(path.fileSystemRepresentation) : NULL;
	}
}

char *ow_main_bundle_path(void) {
	@autoreleasepool {
		NSString *path = [NSBundle mainBundle].bundlePath;
		return strdup(path != nil ? path.fileSystemRepresentation : "");
	}
}

extern void goNoticeClicked(char *info);

// The delegate the notification centre tells of a click; it lives as long as the process.
@interface OWNoticeClicks : NSObject <UNUserNotificationCenterDelegate>
@end

@implementation OWNoticeClicks
- (void)userNotificationCenter:(UNUserNotificationCenter *)center
	didReceiveNotificationResponse:(UNNotificationResponse *)response
	withCompletionHandler:(void (^)(void))completionHandler {
	@autoreleasepool {
		NSDictionary *info = response.notification.request.content.userInfo;
		NSData *data = info != nil && [NSJSONSerialization isValidJSONObject:info]
			? [NSJSONSerialization dataWithJSONObject:info options:0 error:nil] : nil;
		NSString *text = data != nil ? [[[NSString alloc] initWithData:data encoding:NSUTF8StringEncoding] autorelease] : nil;
		goNoticeClicked((char *)(text != nil ? text.UTF8String : "{}"));
	}
	completionHandler();
}

- (void)userNotificationCenter:(UNUserNotificationCenter *)center
	willPresentNotification:(UNNotification *)notification
	withCompletionHandler:(void (^)(UNNotificationPresentationOptions))completionHandler {
	completionHandler(UNNotificationPresentationOptionBanner | UNNotificationPresentationOptionList |
		UNNotificationPresentationOptionSound);
}
@end

void ow_notify_listen(void) {
	@autoreleasepool {
		static OWNoticeClicks *clicks;
		clicks = [[OWNoticeClicks alloc] init];
		[UNUserNotificationCenter currentNotificationCenter].delegate = clicks;
	}
}

void ow_run_main(void) {
	CFRunLoopRun();
}

void ow_notify_remove(const char *id) {
	@autoreleasepool {
		NSString *identifier = [NSString stringWithUTF8String:id];
		if (identifier == nil) return;
		UNUserNotificationCenter *center = [UNUserNotificationCenter currentNotificationCenter];
		[center removePendingNotificationRequestsWithIdentifiers:@[ identifier ]];
		[center removeDeliveredNotificationsWithIdentifiers:@[ identifier ]];
	}
}
