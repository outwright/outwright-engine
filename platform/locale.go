// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package platform

import (
	"os"
	"strings"
)

// Locale is the owner's locale as the system has it, in BCP 47 ("sv-SE", "en-GB"); "" when the
// system names none. Mail written follows it: the quote's language and its date's form.
type Locale interface {
	Locale() string
}

// EnvLocale is the locale the environment names, for a system with no locale service of its own:
// LC_ALL, else LC_MESSAGES, else LANG.
type EnvLocale struct{}

// Locale reads "sv_SE.UTF-8@euro" as "sv-SE"; C, POSIX or nothing is "".
func (EnvLocale) Locale() string {
	for _, name := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if v := os.Getenv(name); v != "" {
			return bcp47(v)
		}
	}
	return ""
}

// bcp47 is a POSIX locale name as a BCP 47 tag: its encoding and modifier left off, "_" as "-".
func bcp47(posix string) string {
	tag, _, _ := strings.Cut(posix, ".")
	tag, _, _ = strings.Cut(tag, "@")
	if tag == "C" || tag == "POSIX" {
		return ""
	}
	return strings.ReplaceAll(tag, "_", "-")
}
