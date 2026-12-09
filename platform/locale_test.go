// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package platform

import "testing"

// The environment's locale as BCP 47: LC_ALL before LC_MESSAGES before LANG, its encoding and
// modifier left off; C, POSIX or nothing is no locale.
func TestTheEnvironmentsLocale(t *testing.T) {
	for _, c := range []struct {
		all, messages, lang, want string
	}{
		{"", "", "sv_SE.UTF-8", "sv-SE"},
		{"en_GB.UTF-8", "", "sv_SE.UTF-8", "en-GB"},
		{"", "de_AT@euro", "sv_SE.UTF-8", "de-AT"},
		{"", "", "en", "en"},
		{"C", "", "sv_SE.UTF-8", ""},
		{"", "", "POSIX", ""},
		{"", "", "", ""},
	} {
		t.Setenv("LC_ALL", c.all)
		t.Setenv("LC_MESSAGES", c.messages)
		t.Setenv("LANG", c.lang)
		if got := (EnvLocale{}).Locale(); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
}
