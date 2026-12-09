// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// DNS-SD through the system's dns_sd API (neighbours_darwin.c), for neighbours_darwin.go. Each
// call's replies come to the Go side under ctx, a cgo.Handle, while ow_dnssd_process runs.

#include <dns_sd.h>
#include <stdint.h>

// ow_dnssd_register announces name of type on every interface, peer-to-peer links included, at
// port (host order), without renaming it on a conflict.
DNSServiceErrorType ow_dnssd_register(DNSServiceRef *ref, const char *name, const char *type, uint16_t port, uintptr_t ctx);

// ow_dnssd_browse browses for type in the local domain on the shared connection *ref holds.
DNSServiceErrorType ow_dnssd_browse(DNSServiceRef *ref, const char *type, uintptr_t ctx);

// ow_dnssd_resolve resolves one instance found, on the shared connection *ref holds.
DNSServiceErrorType ow_dnssd_resolve(DNSServiceRef *ref, uint32_t interface, const char *name, const char *type, const char *domain, uintptr_t ctx);

// ow_dnssd_process waits up to ms for a reply on ref and handles what came: 1 handled, 0 none
// came, or a negative DNSServiceErrorType.
int ow_dnssd_process(DNSServiceRef ref, int ms);
