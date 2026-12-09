// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

#include <arpa/inet.h>
#include <poll.h>
#include "neighbours_darwin.h"
#include "_cgo_export.h"

static void DNSSD_API registered(DNSServiceRef ref, DNSServiceFlags flags, DNSServiceErrorType error, const char *name,
    const char *type, const char *domain, void *ctx) {
    owNeighboursRegistered((uintptr_t)ctx, error);
}

DNSServiceErrorType ow_dnssd_register(DNSServiceRef *ref, const char *name, const char *type, uint16_t port, uintptr_t ctx) {
    return DNSServiceRegister(ref, kDNSServiceFlagsIncludeP2P | kDNSServiceFlagsNoAutoRename, kDNSServiceInterfaceIndexAny,
        name, type, "local.", NULL, htons(port), 0, NULL, registered, (void *)ctx);
}

static void DNSSD_API browsed(DNSServiceRef ref, DNSServiceFlags flags, uint32_t interface, DNSServiceErrorType error,
    const char *name, const char *type, const char *domain, void *ctx) {
    owNeighboursBrowsed((uintptr_t)ctx, (flags & kDNSServiceFlagsAdd) != 0, interface, error, (char *)name, (char *)type,
        (char *)domain);
}

DNSServiceErrorType ow_dnssd_browse(DNSServiceRef *ref, const char *type, uintptr_t ctx) {
    return DNSServiceBrowse(ref, kDNSServiceFlagsShareConnection | kDNSServiceFlagsIncludeP2P, kDNSServiceInterfaceIndexAny,
        type, "local.", browsed, (void *)ctx);
}

static void DNSSD_API resolved(DNSServiceRef ref, DNSServiceFlags flags, uint32_t interface, DNSServiceErrorType error,
    const char *fullname, const char *host, uint16_t port, uint16_t txtLength, const unsigned char *txt, void *ctx) {
    owNeighboursResolved((uintptr_t)ctx, error, (char *)host, ntohs(port));
}

DNSServiceErrorType ow_dnssd_resolve(DNSServiceRef *ref, uint32_t interface, const char *name, const char *type, const char *domain, uintptr_t ctx) {
    return DNSServiceResolve(ref, kDNSServiceFlagsShareConnection | kDNSServiceFlagsIncludeP2P, interface, name, type,
        domain, resolved, (void *)ctx);
}

int ow_dnssd_process(DNSServiceRef ref, int ms) {
    struct pollfd fd = { .fd = DNSServiceRefSockFD(ref), .events = POLLIN };
    if (fd.fd < 0) {
        return kDNSServiceErr_BadReference;
    }
    int ready = poll(&fd, 1, ms);
    if (ready <= 0) {
        return 0;
    }
    DNSServiceErrorType error = DNSServiceProcessResult(ref);
    return error == kDNSServiceErr_NoError ? 1 : error;
}
