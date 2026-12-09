// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"regexp"
	"testing"

	"github.com/outwright/outwright-engine/platform"
)

var _ platform.Locale = Locale{}

// The Mac's current locale reads as a BCP 47 tag: a language, then subtags, no "_" or "@".
func TestTheMacsLocaleIsATag(t *testing.T) {
	got := Locale{}.Locale()
	if !regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z0-9]{2,8})*$`).MatchString(got) {
		t.Fatalf("locale %q", got)
	}
}
