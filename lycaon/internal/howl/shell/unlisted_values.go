package shell

import "github.com/lycaon/lycaon/internal/howl/internal/admit"

// noteUnlistedValues records the closed columns that alone left a completed
// statement without rows. The relation must stand once in the FROM of a plain
// SELECT, where a read that matches nothing leaves nothing to answer; SQLite's
// own filter comparison supplies the column and compared value.
func (s *session) noteUnlistedValues(p *admit.Plan) {
	found := s.records.UnlistedValues()
	if len(found) == 0 {
		return
	}
	shape := admit.ClassifySelect(p)
	if !shape.PlainSelect {
		return
	}
	for _, value := range found {
		table := shape.Tables[admit.Fold(value.Relation)]
		if table.Count != 1 || table.Nullable || table.Supplying != 1 {
			continue
		}
		s.result.UnlistedValues = append(s.result.UnlistedValues, UnlistedValue{Relation: value.Relation, Column: value.Column, Allowed: value.Allowed})
	}
}
