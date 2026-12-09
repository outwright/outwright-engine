// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"testing"

	"github.com/outwright/outwright-engine/adapters/jmap"
)

// A message's text is shown from its values only when its whole structure was read and holds no
// protected part: a structure empty or cut short says nothing, and the blob is downloaded instead.
func TestValuesNeedTheWholeStructure(t *testing.T) {
	t.Parallel()
	text := jmap.BodyPart{PartID: "1", Type: "text/plain"}
	e := jmap.Email{TextBody: []jmap.BodyPart{text}, BodyValues: map[string]jmap.BodyValue{"1": {Value: "Hello"}}}
	if got := valueParts(e); got != nil {
		t.Errorf("an email of no structure read gave %d parts", len(got))
	}
	e.BodyStructure, e.Types = []jmap.BodyPart{text}, []string{"text/plain"}
	if got := valueParts(e); got != nil {
		t.Errorf("an email whose structure was cut gave %d parts", len(got))
	}
	e.WholeStructure = true
	if got := valueParts(e); len(got) == 0 {
		t.Error("an email of a whole plain structure gave no parts")
	}
}
