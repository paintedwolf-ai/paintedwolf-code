package admit

import (
	"github.com/lycaon/lycaon/internal/howl/schema"
	"modernc.org/sqlite"
)

// Effect uses only SQLite's prepared actions for write classification. Tokens
// refine the scope of a proven single target. Unknown forms (including CTEs
// and cascades) never inherit a predicate from a different statement or table.
// The strings are a closed vocabulary, safe to present without SQL or values.
func (p *Plan) Effect(o Object, tableDDL []string) (string, bool) {
	seen := map[sqlite.AuthorizerActionCode]bool{}
	// A trigger on this table can change rows the statement's own filter
	// leaves out.
	triggered := false
	for a := range p.actions {
		switch a.Code {
		case sqlite.AuthAlterTable:
			if schema.Fold(a.X) == o.DB && schema.Fold(a.Y) == o.Name {
				seen[a.Code] = true
			}
		default:
			if schema.Fold(a.Database) == o.DB && schema.Fold(a.X) == o.Name {
				seen[a.Code] = true
				triggered = triggered || a.Origin != "" && (a.Code == sqlite.AuthDelete || a.Code == sqlite.AuthUpdate)
			}
		}
	}
	switch {
	case seen[sqlite.AuthDropTable]:
		return "drop table", true
	case seen[sqlite.AuthDropView]:
		return "drop view", false
	case seen[sqlite.AuthDropIndex]:
		return "drop index", false
	case seen[sqlite.AuthDropTrigger]:
		return "drop trigger", false
	case seen[sqlite.AuthCreateTrigger]:
		return "create trigger", false
	case seen[sqlite.AuthAlterTable]:
		if keyword(p.Tokens, "drop") {
			return "drop column", true
		}
		return "alter table", false
	case seen[sqlite.AuthCreateTable]:
		return "create table", false
	case seen[sqlite.AuthCreateView]:
		return "create view", false
	case seen[sqlite.AuthCreateIndex]:
		return "create index", false
	case seen[sqlite.AuthInsert] && seen[sqlite.AuthUpdate]:
		return "insert or update (up to all rows)", true
	case seen[sqlite.AuthInsert] && (keyword(p.Tokens, "replace") || keyword(tableDDL, "replace")):
		return "replace", true
	case seen[sqlite.AuthDelete] && seen[sqlite.AuthUpdate]:
		return "delete or update (up to all rows)", true
	case triggered && seen[sqlite.AuthDelete]:
		return "delete (up to all rows)", true
	case triggered:
		return "update (up to all rows)", true
	case seen[sqlite.AuthDelete]:
		return p.scope(o, "delete"), true
	case seen[sqlite.AuthUpdate]:
		if keyword(p.Tokens, "replace") || keyword(tableDDL, "replace") {
			return "update or replace (up to all rows)", true
		}
		return p.scope(o, "update"), true
	case seen[sqlite.AuthInsert]:
		return "insert", false
	}
	// Includes the parent table of an index and host-owned create-only imports.
	return "schema change", false
}

func keyword(tokens []string, word string) bool {
	for _, t := range tokens {
		if schema.Fold(t) == word {
			return true
		}
	}
	return false
}

func (p *Plan) scope(o Object, verb string) string {
	unknown := verb + " (up to all rows)"
	t := p.Tokens
	if len(t) < 3 || schema.Fold(t[0]) != verb {
		return unknown
	}
	i := 1
	if verb == "delete" {
		if schema.Fold(t[i]) != "from" {
			return unknown
		}
		i++
	}
	if i+2 < len(t) && t[i+1] == "." {
		if Identifier(t[i]) != o.DB {
			return unknown
		}
		i += 2
	}
	if Identifier(t[i]) != o.Name {
		return unknown
	}
	depth := 0
	for _, token := range t[i+1:] {
		switch schema.Fold(token) {
		case "(":
			depth++
		case ")":
			depth--
		case "returning", "limit", "order":
			if depth == 0 {
				return unknown
			}
		case "where":
			if depth == 0 {
				return verb + " (filtered)"
			}
		}
	}
	return verb + " (all rows)"
}
