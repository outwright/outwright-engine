// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

/*
#cgo LDFLAGS: -framework CoreFoundation -framework Security
#include <CoreFoundation/CoreFoundation.h>
#include <Security/Security.h>
#include <stdlib.h>
#include <string.h>

// ow_secret_query is the query for one generic password: the service and the key as its account.
// With an access group (group not NULL), the item is in the data protection keychain under it;
// without, in the login keychain.
static CFMutableDictionaryRef ow_secret_query(const char *service, const char *key, const char *group) {
	CFStringRef s = CFStringCreateWithCString(NULL, service, kCFStringEncodingUTF8);
	CFStringRef k = CFStringCreateWithCString(NULL, key, kCFStringEncodingUTF8);
	CFMutableDictionaryRef q = CFDictionaryCreateMutable(NULL, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	if (s == NULL || k == NULL || q == NULL) {
		if (s) CFRelease(s);
		if (k) CFRelease(k);
		if (q) CFRelease(q);
		return NULL;
	}
	CFDictionarySetValue(q, kSecClass, kSecClassGenericPassword);
	CFDictionarySetValue(q, kSecAttrService, s);
	CFDictionarySetValue(q, kSecAttrAccount, k);
	CFRelease(s);
	CFRelease(k);
	if (group != NULL) {
		CFStringRef g = CFStringCreateWithCString(NULL, group, kCFStringEncodingUTF8);
		if (g == NULL) {
			CFRelease(q);
			return NULL;
		}
		CFDictionarySetValue(q, kSecUseDataProtectionKeychain, kCFBooleanTrue);
		CFDictionarySetValue(q, kSecAttrAccessGroup, g);
		CFRelease(g);
	}
	return q;
}

// ow_keychain_groups copies the process's keychain-access-groups entitlement, the groups joined by
// newlines, into a buffer of malloc's the caller frees: 0, or -1 when there is none.
static int ow_keychain_groups(char **out, size_t *outlen) {
	SecTaskRef task = SecTaskCreateFromSelf(NULL);
	if (task == NULL) return -1;
	CFTypeRef v = SecTaskCopyValueForEntitlement(task, CFSTR("keychain-access-groups"), NULL);
	CFRelease(task);
	if (v == NULL) return -1;
	if (CFGetTypeID(v) != CFArrayGetTypeID()) {
		CFRelease(v);
		return -1;
	}
	for (CFIndex i = 0; i < CFArrayGetCount((CFArrayRef)v); i++) {
		CFTypeRef g = CFArrayGetValueAtIndex((CFArrayRef)v, i);
		if (g == NULL || CFGetTypeID(g) != CFStringGetTypeID()) {
			CFRelease(v);
			return -1;
		}
	}
	CFStringRef joined = CFStringCreateByCombiningStrings(NULL, (CFArrayRef)v, CFSTR("\n"));
	CFRelease(v);
	if (joined == NULL) return -1;
	CFIndex max = CFStringGetMaximumSizeForEncoding(CFStringGetLength(joined), kCFStringEncodingUTF8) + 1;
	*out = malloc((size_t)max);
	if (*out == NULL || !CFStringGetCString(joined, *out, max, kCFStringEncodingUTF8)) {
		free(*out);
		*out = NULL;
		CFRelease(joined);
		return -1;
	}
	*outlen = strlen(*out);
	CFRelease(joined);
	return 0;
}

// ow_secret_get copies the value into a buffer of malloc's, which the caller wipes and frees.
static OSStatus ow_secret_get(const char *service, const char *key, const char *group, void **out, size_t *outlen) {
	CFMutableDictionaryRef q = ow_secret_query(service, key, group);
	if (q == NULL) return errSecAllocate;
	CFDictionarySetValue(q, kSecReturnData, kCFBooleanTrue);
	CFDictionarySetValue(q, kSecMatchLimit, kSecMatchLimitOne);
	CFTypeRef result = NULL;
	OSStatus st = SecItemCopyMatching(q, &result);
	CFRelease(q);
	if (st != errSecSuccess) return st;
	if (result == NULL || CFGetTypeID(result) != CFDataGetTypeID()) {
		if (result) CFRelease(result);
		return errSecDecode;
	}
	CFIndex n = CFDataGetLength((CFDataRef)result);
	*out = malloc(n > 0 ? (size_t)n : 1);
	if (*out == NULL) {
		CFRelease(result);
		return errSecAllocate;
	}
	memcpy(*out, CFDataGetBytePtr((CFDataRef)result), (size_t)n);
	*outlen = (size_t)n;
	CFRelease(result);
	return errSecSuccess;
}

// ow_secret_set updates the item, or adds it when there is none: readable after the first unlock,
// on this device only.
static OSStatus ow_secret_set(const char *service, const char *key, const char *group, const void *value, size_t len) {
	CFDataRef data = CFDataCreate(NULL, (const UInt8 *)value, (CFIndex)len);
	if (data == NULL) return errSecAllocate;
	CFTypeRef accessible = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly;
	CFMutableDictionaryRef q = ow_secret_query(service, key, group);
	CFMutableDictionaryRef v = CFDictionaryCreateMutable(NULL, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	if (q == NULL || v == NULL) {
		CFRelease(data);
		if (q) CFRelease(q);
		if (v) CFRelease(v);
		return errSecAllocate;
	}
	CFDictionarySetValue(v, kSecValueData, data);
	CFDictionarySetValue(v, kSecAttrAccessible, accessible);
	OSStatus st = SecItemUpdate(q, v);
	if (st == errSecItemNotFound) {
		CFDictionarySetValue(q, kSecValueData, data);
		CFDictionarySetValue(q, kSecAttrAccessible, accessible);
		st = SecItemAdd(q, NULL);
	}
	CFRelease(data);
	CFRelease(q);
	CFRelease(v);
	return st;
}

// ow_secret_add adds the item only when there is none (errSecDuplicateItem when there is):
// readable after the first unlock, on this device only.
static OSStatus ow_secret_add(const char *service, const char *key, const char *group, const void *value, size_t len) {
	CFDataRef data = CFDataCreate(NULL, (const UInt8 *)value, (CFIndex)len);
	if (data == NULL) return errSecAllocate;
	CFMutableDictionaryRef q = ow_secret_query(service, key, group);
	if (q == NULL) {
		CFRelease(data);
		return errSecAllocate;
	}
	CFDictionarySetValue(q, kSecValueData, data);
	CFDictionarySetValue(q, kSecAttrAccessible, kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly);
	OSStatus st = SecItemAdd(q, NULL);
	CFRelease(data);
	CFRelease(q);
	return st;
}

static OSStatus ow_secret_remove(const char *service, const char *key, const char *group) {
	CFMutableDictionaryRef q = ow_secret_query(service, key, group);
	if (q == NULL) return errSecAllocate;
	OSStatus st = SecItemDelete(q);
	CFRelease(q);
	return st;
}

// ow_secret_remove_all deletes every generic password of the service (under the group, when one
// is given); none there is no error.
static OSStatus ow_secret_remove_all(const char *service, const char *group) {
	CFStringRef s = CFStringCreateWithCString(NULL, service, kCFStringEncodingUTF8);
	CFMutableDictionaryRef q = CFDictionaryCreateMutable(NULL, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	if (s == NULL || q == NULL) {
		if (s) CFRelease(s);
		if (q) CFRelease(q);
		return errSecAllocate;
	}
	CFDictionarySetValue(q, kSecClass, kSecClassGenericPassword);
	CFDictionarySetValue(q, kSecAttrService, s);
	CFRelease(s);
	if (group != NULL) {
		CFStringRef g = CFStringCreateWithCString(NULL, group, kCFStringEncodingUTF8);
		if (g == NULL) {
			CFRelease(q);
			return errSecAllocate;
		}
		CFDictionarySetValue(q, kSecUseDataProtectionKeychain, kCFBooleanTrue);
		CFDictionarySetValue(q, kSecAttrAccessGroup, g);
		CFRelease(g);
	}
	// The login keychain deletes one match a call, the data protection keychain every match: so
	// again until none is left, at most as many times as a store could hold.
	OSStatus st = errSecSuccess;
	for (int i = 0; i < 100000 && st == errSecSuccess; i++) {
		st = SecItemDelete(q);
	}
	CFRelease(q);
	return st == errSecItemNotFound ? errSecSuccess : st;
}

// ow_secret_list copies the accounts of every generic password of the service (under the group,
// when one is given), each followed by a NUL, into a buffer of malloc's the caller frees; none
// there is an empty list.
static OSStatus ow_secret_list(const char *service, const char *group, char **out, size_t *outlen) {
	*out = NULL;
	*outlen = 0;
	CFStringRef s = CFStringCreateWithCString(NULL, service, kCFStringEncodingUTF8);
	CFMutableDictionaryRef q = CFDictionaryCreateMutable(NULL, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	if (s == NULL || q == NULL) {
		if (s) CFRelease(s);
		if (q) CFRelease(q);
		return errSecAllocate;
	}
	CFDictionarySetValue(q, kSecClass, kSecClassGenericPassword);
	CFDictionarySetValue(q, kSecAttrService, s);
	CFRelease(s);
	if (group != NULL) {
		CFStringRef g = CFStringCreateWithCString(NULL, group, kCFStringEncodingUTF8);
		if (g == NULL) {
			CFRelease(q);
			return errSecAllocate;
		}
		CFDictionarySetValue(q, kSecUseDataProtectionKeychain, kCFBooleanTrue);
		CFDictionarySetValue(q, kSecAttrAccessGroup, g);
		CFRelease(g);
	}
	CFDictionarySetValue(q, kSecReturnAttributes, kCFBooleanTrue);
	CFDictionarySetValue(q, kSecMatchLimit, kSecMatchLimitAll);
	CFTypeRef result = NULL;
	OSStatus st = SecItemCopyMatching(q, &result);
	CFRelease(q);
	if (st == errSecItemNotFound) return errSecSuccess;
	if (st != errSecSuccess) return st;
	if (result == NULL || CFGetTypeID(result) != CFArrayGetTypeID()) {
		if (result) CFRelease(result);
		return errSecDecode;
	}
	CFArrayRef items = (CFArrayRef)result;
	size_t cap = 0;
	for (CFIndex i = 0; i < CFArrayGetCount(items); i++) {
		CFTypeRef d = CFArrayGetValueAtIndex(items, i);
		if (d == NULL || CFGetTypeID(d) != CFDictionaryGetTypeID()) continue;
		CFTypeRef a = CFDictionaryGetValue((CFDictionaryRef)d, kSecAttrAccount);
		if (a == NULL || CFGetTypeID(a) != CFStringGetTypeID()) continue;
		cap += (size_t)CFStringGetMaximumSizeForEncoding(CFStringGetLength((CFStringRef)a), kCFStringEncodingUTF8) + 1;
	}
	*out = malloc(cap > 0 ? cap : 1);
	if (*out == NULL) {
		CFRelease(result);
		return errSecAllocate;
	}
	size_t n = 0;
	for (CFIndex i = 0; i < CFArrayGetCount(items); i++) {
		CFTypeRef d = CFArrayGetValueAtIndex(items, i);
		if (d == NULL || CFGetTypeID(d) != CFDictionaryGetTypeID()) continue;
		CFTypeRef a = CFDictionaryGetValue((CFDictionaryRef)d, kSecAttrAccount);
		if (a == NULL || CFGetTypeID(a) != CFStringGetTypeID()) continue;
		if (!CFStringGetCString((CFStringRef)a, *out + n, (CFIndex)(cap - n), kCFStringEncodingUTF8)) continue;
		n += strlen(*out + n) + 1;
	}
	*outlen = n;
	CFRelease(result);
	return errSecSuccess;
}

static void ow_wipe(void *p, size_t n) { memset_s(p, n, 0, n); }
*/
import "C"

import (
	"fmt"
	"strings"
	"unsafe"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
)

// The Security framework's statuses the secrets tell apart.
const (
	errSecSuccess               = 0
	errSecItemNotFound          = -25300
	errSecDuplicateItem         = -25299
	errSecInteractionNotAllowed = -25308
	errSecNoSuchKeychain        = -25294
	errSecAuthFailed            = -25293
	errSecUserCanceled          = -128
)

// KeychainError is a keychain call that failed, with its OSStatus; it never carries a value.
type KeychainError struct {
	Op     string
	Status int32
}

func (e *KeychainError) Error() string {
	return fmt.Sprintf("darwin: keychain %s: OSStatus %d", e.Op, e.Status)
}

// Unreachable is whether the keychain could not be reached at all (locked, no login session, no
// keychain), rather than refusing this one item.
func (e *KeychainError) Unreachable() bool {
	switch e.Status {
	case errSecInteractionNotAllowed, errSecNoSuchKeychain, errSecAuthFailed:
		return true
	}
	return false
}

// Declined is whether the owner refused macOS's prompt to let us read the item (Deny, Cancel).
func (e *KeychainError) Declined() bool { return e.Status == errSecUserCanceled }

// keychain keeps secrets as generic passwords of one service, the key as the item's account,
// readable after the first unlock and never leaving this device. With an access group they are
// in the data protection keychain under it, else in the login keychain.
type keychain struct {
	service string
	group   string
}

// Secrets is the keychain's secrets under service; the daemon's is "app.outwright.daemon" for the
// owner's own home, with the home's identity after it for another (ForHome). A
// binary signed with the keychain-access-groups entitlement (the release's Outwright.app helpers)
// keeps them in the data protection keychain under its first group, which the next version
// signed by the same team reads without asking; any other (an unsigned or ad-hoc build, go
// install) in the login keychain.
//
// Secrets a login-keychain release kept move into the group on first read.
func Secrets(service string) platform.Secrets {
	group := keychainGroup(entitledKeychainGroups())
	if group == "" {
		return keychain{service: service}
	}
	return migrating{group: keychain{service: service, group: group}, login: keychain{service: service}}
}

// keychainGroup is the access group the secrets are kept under, from the entitlement's groups:
// the first that is a name, or none for the login keychain.
func keychainGroup(entitled []string) string {
	for _, g := range entitled {
		if g != "" && !strings.ContainsRune(g, 0) {
			return g
		}
	}
	return ""
}

// entitledKeychainGroups is the process's keychain-access-groups entitlement, none when its
// signature carries none.
func entitledKeychainGroups() []string {
	var out *C.char
	var n C.size_t
	if C.ow_keychain_groups(&out, &n) != 0 {
		return nil
	}
	defer C.free(unsafe.Pointer(out))
	return strings.Split(C.GoStringN(out, C.int(n)), "\n")
}

func (k keychain) names(key string) (service, account, group *C.char, err error) {
	if key == "" || strings.ContainsRune(key, 0) || k.service == "" || strings.ContainsRune(k.service, 0) {
		return nil, nil, nil, platform.ErrSecretKey
	}
	if k.group != "" {
		group = C.CString(k.group)
	}
	return C.CString(k.service), C.CString(key), group, nil
}

// free releases what names made.
func free(s, a, g *C.char) {
	C.free(unsafe.Pointer(s))
	C.free(unsafe.Pointer(a))
	if g != nil {
		C.free(unsafe.Pointer(g))
	}
}

// ForHome is the secrets of another home than the owner's own: under the service with the home's
// identity after it ("app.outwright.daemon.<identity>"), so they are kept apart from the owner's.
// "" is the owner's home, these secrets.
func (k keychain) ForHome(identity string) platform.Secrets {
	if identity == "" {
		return k
	}
	return keychain{service: k.service + "." + identity, group: k.group}
}

// Get is the value under key.
func (k keychain) Get(key string) (model.Secret, bool, error) {
	s, a, g, err := k.names(key)
	if err != nil {
		return model.Secret{}, false, err
	}
	defer free(s, a, g)
	var out unsafe.Pointer
	var n C.size_t
	st := C.ow_secret_get(s, a, g, &out, &n)
	if st == errSecItemNotFound {
		return model.Secret{}, false, nil
	}
	if st != errSecSuccess {
		return model.Secret{}, false, &KeychainError{Op: "get", Status: int32(st)}
	}
	defer C.free(out)
	defer C.ow_wipe(out, n)
	return model.NewSecret(C.GoStringN((*C.char)(out), C.int(n))), true, nil
}

// Set keeps v under key.
func (k keychain) Set(key string, v model.Secret) error {
	s, a, g, err := k.names(key)
	if err != nil {
		return err
	}
	defer free(s, a, g)
	value := v.Reveal()
	buf := C.CBytes([]byte(value))
	n := C.size_t(len(value))
	defer C.free(buf)
	defer C.ow_wipe(buf, n)
	if st := C.ow_secret_set(s, a, g, buf, n); st != errSecSuccess {
		return &KeychainError{Op: "set", Status: int32(st)}
	}
	return nil
}

// Remove takes the value under key away.
func (k keychain) Remove(key string) error {
	s, a, g, err := k.names(key)
	if err != nil {
		return err
	}
	defer free(s, a, g)
	if st := C.ow_secret_remove(s, a, g); st != errSecSuccess && st != errSecItemNotFound {
		return &KeychainError{Op: "remove", Status: int32(st)}
	}
	return nil
}

// KeychainGroup is the access group the secrets are kept under, false when the process is
// entitled to none and keeps them in the login keychain.
func KeychainGroup() (string, bool) {
	group := keychainGroup(entitledKeychainGroups())
	return group, group != ""
}

// Add keeps v under key only when there is none: platform.ErrSecretExists when there is.
func (k keychain) Add(key string, v model.Secret) error {
	s, a, g, err := k.names(key)
	if err != nil {
		return err
	}
	defer free(s, a, g)
	value := v.Reveal()
	buf := C.CBytes([]byte(value))
	n := C.size_t(len(value))
	defer C.free(buf)
	defer C.ow_wipe(buf, n)
	switch st := C.ow_secret_add(s, a, g, buf, n); st {
	case errSecSuccess:
		return nil
	case errSecDuplicateItem:
		return platform.ErrSecretExists
	default:
		return &KeychainError{Op: "add", Status: int32(st)}
	}
}

// List is every key the service holds.
func (k keychain) List() ([]string, error) {
	if k.service == "" || strings.ContainsRune(k.service, 0) || strings.ContainsRune(k.group, 0) {
		return nil, platform.ErrSecretKey
	}
	s := C.CString(k.service)
	defer C.free(unsafe.Pointer(s))
	var g *C.char
	if k.group != "" {
		g = C.CString(k.group)
		defer C.free(unsafe.Pointer(g))
	}
	var out *C.char
	var n C.size_t
	if st := C.ow_secret_list(s, g, &out, &n); st != errSecSuccess {
		return nil, &KeychainError{Op: "list", Status: int32(st)}
	}
	defer C.free(unsafe.Pointer(out))
	return accountList(C.GoStringN(out, C.int(n))), nil
}

// accountList is the accounts of ow_secret_list's answer, each ended by a NUL, without empty ones.
func accountList(raw string) []string {
	var keys []string
	for key := range strings.SplitSeq(raw, "\x00") {
		if key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

// RemoveAll takes every secret of the service away.
func (k keychain) RemoveAll() error {
	if k.service == "" || strings.ContainsRune(k.service, 0) || strings.ContainsRune(k.group, 0) {
		return platform.ErrSecretKey
	}
	s := C.CString(k.service)
	defer C.free(unsafe.Pointer(s))
	var g *C.char
	if k.group != "" {
		g = C.CString(k.group)
		defer C.free(unsafe.Pointer(g))
	}
	if st := C.ow_secret_remove_all(s, g); st != errSecSuccess {
		return &KeychainError{Op: "remove all", Status: int32(st)}
	}
	return nil
}
