// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// The reminders through UserNotifications (notify_darwin.m), for notify_darwin.go.

// ow_notify_available is 1 when the bundle at path (the one the process's executable is in) has an
// identifier: the notification centre exists only for such a bundle (asked outside one, it throws).
int ow_notify_available(const char *path);

// ow_main_bundle_identifier is the process's main bundle's identifier, malloc'd for the caller to
// free, or NULL for none.
char *ow_main_bundle_identifier(void);

// ow_main_bundle_served is 1 when the process's main bundle, the one the notification centre
// serves, is an app bundle with an identifier.
int ow_main_bundle_served(void);

// ow_notify_authorize asks the owner once (later calls answer as before) and waits for the
// answer: 1 allowed, 0 not, -1 no answer in time. *code is the system's error code, 0 for none.
int ow_notify_authorize(long *code);

// ow_notify_add shows title and body under id in seconds (at once for 0 or less), in place of
// anything under id, grouped under thread (none for ""), with the sound when sound is 1 and
// quietly (passive) when passive is 1: 0, or the system's error code (-1 for no answer in time).
long ow_notify_add(const char *id, const char *title, const char *body, const char *thread, const char *info,
	double seconds, int sound, int passive);

// ow_notify_allowed is 1 when the owner allows this bundle's notifications.
int ow_notify_allowed(void);

// ow_notify_chime plays the owner's alert sound once.
void ow_notify_chime(void);

// ow_front_app_path is the path of the app in front, malloc'd for the caller to free, or NULL.
char *ow_front_app_path(void);

// ow_main_bundle_path is the process's main bundle's path, malloc'd for the caller to free.
char *ow_main_bundle_path(void);

// ow_notify_listen makes clicks on this process's notices reach goNoticeClicked, with the
// notice's user info as JSON.
void ow_notify_listen(void);

// ow_run_main runs the main thread's run loop, for ever.
void ow_run_main(void);

// ow_notify_remove takes what is under id away, pending or shown.
void ow_notify_remove(const char *id);
