// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"reflect"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
)

// merging is the owner's later edits over the server's copy of a create that landed earlier: the
// series event merged field by field (Merged, start being what was first sent), then the edits
// of single occurrences in order. Without a series event on either side, or without an edit of
// the series event (an invitation's answers and reminder: the owner's own lines, never a field
// merge, which would write the organiser's fields and SEQUENCE), the edits are applied as they
// are.
func (s *Syncer) merging(later []model.EventEdit, start, server ical.Component, uid string) ical.Component {
	seriesEdit := false
	for _, e := range later {
		seriesEdit = seriesEdit || isSeriesEdit(e)
	}
	if !seriesEdit {
		return s.written(later, &server, uid)
	}
	ours := s.written(later, &start, uid)
	first, mine, theirs := Series(start), Series(ours), Series(server)
	if len(first) == 0 || len(mine) == 0 || len(theirs) == 0 || first[0].Base == nil || mine[0].Base == nil || theirs[0].Base == nil {
		return s.written(later, &server, uid)
	}
	rule := theirs[0].Rule
	if !reflect.DeepEqual(mine[0].Rule, first[0].Rule) {
		rule = mine[0].Rule
	}
	details := Merged(*first[0].Base, *mine[0].Base, *theirs[0].Base)
	result := Apply(model.EventEdit{Kind: model.EditUpdate, Details: &details, Rule: rule}, &server, uid, s.account.OwnEmails())
	for _, e := range later {
		if isOccurrenceEdit(e) {
			result = Apply(e, &result, uid, s.account.OwnEmails())
		}
	}
	return result
}

func isSeriesEdit(e model.EventEdit) bool {
	return e.Kind == model.EditUpdate && e.Scope.Occurrence == nil
}

func isOccurrenceEdit(e model.EventEdit) bool {
	return (e.Kind == model.EditUpdate || e.Kind == model.EditDelete) && e.Scope.Occurrence != nil
}
