// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"reflect"
	"testing"
)

// Merging keeps every line of both reports, whatever list it is in.
func TestAMergedReportKeepsEveryList(t *testing.T) {
	var one, other Report
	for _, r := range []*Report{&one, &other} {
		v := reflect.ValueOf(r).Elem()
		for i := range v.NumField() {
			f := v.Field(i)
			f.Set(reflect.Append(f, reflect.Zero(f.Type().Elem())))
		}
	}

	one.Merge(other)

	v := reflect.ValueOf(one)
	for i := range v.NumField() {
		if n := v.Field(i).Len(); n != 2 {
			t.Errorf("%s has %d lines, want 2", v.Type().Field(i).Name, n)
		}
	}
}
