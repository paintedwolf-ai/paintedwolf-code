package shell

import (
	"database/sql"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
)

// noteUnlistedValues records the closed columns that alone left a completed
// statement without rows. The relation must stand once in the FROM of a plain
// SELECT, where a read that matches nothing leaves nothing to answer, and the
// statement or its parameters must name the value, so a value another table
// supplied is left alone.
func (s *session) noteUnlistedValues(p *admit.Plan) {
	found := s.records.UnlistedValues()
	if len(found) == 0 {
		return
	}
	shape := admit.ClassifySelect(p)
	if !shape.PlainSelect {
		return
	}
	named := s.namedValues(p)
	for _, value := range found {
		table := shape.Tables[admit.Fold(value.Relation)]
		if table.Count != 1 || table.Nullable || table.Nested ||
			slices.ContainsFunc(value.Values, func(v string) bool { return !named[v] }) {
			continue
		}
		s.result.UnlistedValues = append(s.result.UnlistedValues, UnlistedValue{Relation: value.Relation, Column: value.Column, Allowed: value.Allowed})
	}
}

// namedValues returns the text the statement's literals and parameters hold.
func (s *session) namedValues(p *admit.Plan) map[string]bool {
	named := map[string]bool{}
	for _, token := range p.Tokens {
		if len(token) > 1 && token[0] == '\'' && token[len(token)-1] == '\'' {
			named[strings.ReplaceAll(token[1:len(token)-1], "''", "'")] = true
		}
	}
	for _, argument := range s.arguments {
		if parameter, ok := argument.(sql.NamedArg); ok {
			argument = parameter.Value
		}
		if text, ok := argument.(string); ok {
			named[text] = true
		}
	}
	return named
}
