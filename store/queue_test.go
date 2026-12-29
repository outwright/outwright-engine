// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"reflect"
	"slices"

	"github.com/outwright/outwright-engine/model"
)

func actions(p []PendingAction) []model.Action {
	var out []model.Action
	for _, a := range p {
		out = append(out, a.Action)
	}
	return out
}

// sameActions is whether two lists hold the same actions in order (an action holds a slice, so it
// isn't comparable).
func sameActions(a, b []model.Action) bool {
	return slices.EqualFunc(a, b, func(x, y model.Action) bool { return reflect.DeepEqual(x, y) })
}
