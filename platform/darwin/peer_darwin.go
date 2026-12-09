// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

/*
#cgo LDFLAGS: -framework CoreFoundation -framework Security
#include <CoreFoundation/CoreFoundation.h>
#include <Security/Security.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <bsm/libbsm.h>
#include <stdlib.h>

static SecRequirementRef ow_requirement(const char *text) {
	CFStringRef s = CFStringCreateWithCString(NULL, text, kCFStringEncodingUTF8);
	if (s == NULL) return NULL;
	SecRequirementRef r = NULL;
	OSStatus st = SecRequirementCreateWithString(s, kSecCSDefaultFlags, &r);
	CFRelease(s);
	return st == errSecSuccess ? r : NULL;
}

static int ow_requirement_compiles(const char *text) {
	SecRequirementRef r = ow_requirement(text);
	if (r == NULL) return 0;
	CFRelease(r);
	return 1;
}

// ow_get_task_allow: whether an entitlements dictionary grants get-task-allow (macOS's key or
// the one iOS apps carry), which lets another process take the app over.
static int ow_get_task_allow(CFDictionaryRef ents) {
	if (ents == NULL || CFGetTypeID(ents) != CFDictionaryGetTypeID()) return 0;
	const CFStringRef keys[] = {CFSTR("com.apple.security.get-task-allow"), CFSTR("get-task-allow")};
	for (int i = 0; i < 2; i++) {
		CFTypeRef v = CFDictionaryGetValue(ents, keys[i]);
		if (v != NULL && (CFGetTypeID(v) != CFBooleanGetTypeID() || CFBooleanGetValue(v))) return 1;
	}
	return 0;
}

// ow_peer_identifier: 1 when the process at the other end of the Unix socket fd has a valid
// signature meeting the requirement, found from its audit token and never from its pid; its
// signed identifier is copied into id, its signature's flags into flags, whether it is entitled
// to get-task-allow into gta, and whether it also meets the requirement store (when given) into
// signed_by_store.
static int ow_peer_identifier(int fd, const char *text, const char *store, char *id, size_t idlen, uint32_t *flags, int *gta, int *signed_by_store) {
	audit_token_t token;
	socklen_t len = sizeof(token);
	if (getsockopt(fd, SOL_LOCAL, LOCAL_PEERTOKEN, &token, &len) != 0 || len != sizeof(token)) return 0;
	CFDataRef data = CFDataCreate(NULL, (const UInt8 *)&token, sizeof(token));
	if (data == NULL) return 0;
	const void *keys[] = {kSecGuestAttributeAudit};
	const void *values[] = {data};
	CFDictionaryRef attrs = CFDictionaryCreate(NULL, keys, values, 1, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFRelease(data);
	if (attrs == NULL) return 0;
	SecCodeRef code = NULL;
	OSStatus st = SecCodeCopyGuestWithAttributes(NULL, attrs, kSecCSDefaultFlags, &code);
	CFRelease(attrs);
	if (st != errSecSuccess || code == NULL) return 0;
	SecRequirementRef req = ow_requirement(text);
	if (req == NULL) { CFRelease(code); return 0; }
	st = SecCodeCheckValidity(code, kSecCSDefaultFlags, req);
	CFRelease(req);
	*signed_by_store = 0;
	if (st == errSecSuccess && store != NULL) {
		SecRequirementRef sreq = ow_requirement(store);
		if (sreq == NULL) { CFRelease(code); return 0; }
		*signed_by_store = SecCodeCheckValidity(code, kSecCSDefaultFlags, sreq) == errSecSuccess;
		CFRelease(sreq);
	}
	int ok = 0;
	CFDictionaryRef info = NULL;
	if (st == errSecSuccess && SecCodeCopySigningInformation((SecStaticCodeRef)code, kSecCSSigningInformation, &info) == errSecSuccess && info != NULL) {
		CFStringRef ident = CFDictionaryGetValue(info, kSecCodeInfoIdentifier);
		if (ident != NULL && CFGetTypeID(ident) == CFStringGetTypeID() && CFStringGetCString(ident, id, idlen, kCFStringEncodingUTF8)) ok = 1;
		*flags = 0;
		CFNumberRef f = CFDictionaryGetValue(info, kSecCodeInfoFlags);
		if (f != NULL && CFGetTypeID(f) == CFNumberGetTypeID()) {
			int64_t n = 0;
			if (CFNumberGetValue(f, kCFNumberSInt64Type, &n) && n >= 0 && n <= 0xffffffff) *flags = (uint32_t)n;
		}
		*gta = ow_get_task_allow(CFDictionaryGetValue(info, kSecCodeInfoEntitlementsDict));
		CFRelease(info);
	}
	CFRelease(code);
	return ok;
}
*/
import "C"

import (
	"net"
	"regexp"
	"strings"
	"unsafe"
)

// teamID is the form of an Apple developer team id; anything else could change the requirement.
var teamID = regexp.MustCompile(`^[A-Z0-9]{10}$`)

// identifierPrefix starts the signed identifier of every Outwright app. The requirement language
// has no prefix match for identifiers, so it is checked on the identifier the signature carries.
const identifierPrefix = "app.outwright."

// requirement is what one of the team's apps meets: anchored at Apple, and signed with the
// team's own certificate (a Developer ID or development build) or by Apple for the Mac App
// Store, whose leaf certificate is Apple's and whose team is in its Apple-signed entitlements.
func requirement(team string) string {
	return `anchor apple generic and (certificate leaf[subject.OU] = "` + team +
		`" or certificate leaf[field.1.2.840.113635.100.6.1.9] exists and entitlement["com.apple.developer.team-identifier"] = "` + team + `")`
}

// storeRequirement is what Apple's App Store signature meets: a leaf certificate that is Apple's
// own Mac App Store one, the alternative requirement admits besides the team's own certificate
// (Developer ID or development).
const storeRequirement = `anchor apple generic and certificate leaf[field.1.2.840.113635.100.6.1.9] exists`

// runtimeFlag is the hardened runtime's code signature flag (kSecCodeSignatureRuntime).
const runtimeFlag uint32 = 0x10000

// releaseSigned is whether a signature is one a release makes: never with get-task-allow, which
// lets another process attach to it, and, when the team signed it (Developer ID or development),
// only with the hardened runtime, without which it could load another's code. An App Store build
// is signed by Apple and need not have the hardened runtime.
func releaseSigned(flags uint32, getTaskAllow, appStore bool) bool {
	if getTaskAllow {
		return false
	}
	return appStore || flags&runtimeFlag != 0
}

// Peers verifies a peer process from its audit token and code signature.
type Peers struct {
	requirement string
}

// NewPeers verifies against a team id; with none, or a malformed one, it verifies nobody, and
// every confirm goes to the system alert.
func NewPeers(team string) *Peers {
	if !teamID.MatchString(team) {
		return &Peers{}
	}
	return &Peers{requirement: requirement(team)}
}

// IsOurApp is whether the process at the other end of conn is one of Outwright's own apps, as a
// release signs them (releaseSigned).
func (p *Peers) IsOurApp(conn net.Conn) bool {
	if p.requirement == "" {
		return false
	}
	sig, ok := peerSignature(conn, p.requirement)
	return ok && ourIdentifier(sig.identifier) && releaseSigned(sig.flags, sig.getTaskAllow, sig.appStore)
}

// daemonIdentifier is the signed identifier of the daemon's own bundle in the Mac app: it starts
// as an app's does, and is never one, so the daemon never counts as an app that may answer.
const daemonIdentifier = "app.outwright.daemon"

// ourIdentifier is whether a signed identifier is one of Outwright's apps'.
func ourIdentifier(id string) bool {
	return strings.HasPrefix(id, identifierPrefix) && id != daemonIdentifier
}

// signature is what a peer's code signature says: its signed identifier, its flags, whether it
// is entitled to get-task-allow, and whether Apple signed it for the App Store.
type signature struct {
	identifier   string
	flags        uint32
	getTaskAllow bool
	appStore     bool
}

// peerIdentifier answers the signed identifier of the process at the other end of conn, when
// its signature is valid and meets req.
func peerIdentifier(conn net.Conn, req string) (string, bool) {
	sig, ok := peerSignature(conn, req)
	return sig.identifier, ok
}

// peerSignature answers the signature of the process at the other end of conn, when it is valid
// and meets req.
func peerSignature(conn net.Conn, req string) (signature, bool) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return signature{}, false
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return signature{}, false
	}
	text := C.CString(req)
	defer C.free(unsafe.Pointer(text))
	store := C.CString(storeRequirement)
	defer C.free(unsafe.Pointer(store))
	var buf [512]C.char
	var flags C.uint32_t
	var gta, byStore C.int
	var found bool
	if err := raw.Control(func(fd uintptr) {
		found = C.ow_peer_identifier(C.int(fd), text, store, &buf[0], C.size_t(len(buf)), &flags, &gta, &byStore) == 1
	}); err != nil || !found {
		return signature{}, false
	}
	return signature{identifier: C.GoString(&buf[0]), flags: uint32(flags), getTaskAllow: gta != 0, appStore: byStore != 0}, true
}

func requirementCompiles(req string) bool {
	text := C.CString(req)
	defer C.free(unsafe.Pointer(text))
	return C.ow_requirement_compiles(text) == 1
}
