// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package platform_test

import (
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/platform"
)

type fixedLocale string

func (l fixedLocale) Locale() string { return string(l) }

// TestTheServicesLocaleIsTheOneGiven: a composition's own locale service is used, and with none
// the environment's.
func TestTheServicesLocaleIsTheOneGiven(t *testing.T) {
	if got := (platform.Services{Locale: fixedLocale("sv-SE")}).LocaleService().Locale(); got != "sv-SE" {
		t.Errorf("given sv-SE, got %q", got)
	}
	t.Setenv("LC_ALL", "")
	t.Setenv("LANG", "sv_SE.UTF-8")
	if _, ok := (platform.Services{}).LocaleService().(platform.EnvLocale); !ok {
		t.Error("with none given, not the environment's locale")
	}
}

type fixedDevice string

func (d fixedDevice) Name() string { return string(d) }

// TestTheDevicesNameIsTheOneGiven: the system's own name for the device is what a setup names it,
// and with none (or a blank one) the host name, never empty.
func TestTheDevicesNameIsTheOneGiven(t *testing.T) {
	if got := (platform.Services{Device: fixedDevice(" iPad ")}).DeviceName(); got != "iPad" {
		t.Errorf("given iPad, got %q", got)
	}
	for _, s := range []platform.Services{{}, {Device: fixedDevice("  ")}} {
		if got := s.DeviceName(); got == "" || strings.HasSuffix(got, ".local") {
			t.Errorf("with none given, got %q", got)
		}
	}
}
