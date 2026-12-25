package admit

import (
	"github.com/lycaon/lycaon/internal/howl/schema"
	"modernc.org/sqlite"
)

// Effect uses only SQLite's prepared actions for write classification. Tokens
// refine the scope of a proven single target. Unknown forms (including CTEs
// and cascades) never inherit a predicate from a different statement or table.
func (p *Plan) Effect(o Object, tableDDL []string) schema.WriteEffect {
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
		return schema.EffectDropTable
	case seen[sqlite.AuthDropView]:
		return schema.EffectDropView
	case seen[sqlite.AuthDropIndex]:
		return schema.EffectDropIndex
	case seen[sqlite.AuthDropTrigger], seen[sqlite.AuthCreateTrigger]:
		return schema.EffectSchemaChange
	case seen[sqlite.AuthAlterTable]:
		if keyword(p.Tokens, "drop") {
			return schema.EffectDropColumn
		}
		return schema.EffectAlterTable
	case seen[sqlite.AuthCreateTable]:
		return schema.EffectCreateTable
	case seen[sqlite.AuthCreateView]:
		return schema.EffectCreateView
	case seen[sqlite.AuthCreateIndex]:
		return schema.EffectCreateIndex
	case seen[sqlite.AuthInsert] && seen[sqlite.AuthUpdate]:
		return schema.EffectInsertOrUpdate
	case seen[sqlite.AuthInsert] && (keyword(p.Tokens, "replace") || keyword(tableDDL, "replace")):
		return schema.EffectReplace
	case seen[sqlite.AuthDelete] && seen[sqlite.AuthUpdate]:
		return schema.EffectDeleteOrUpdate
	case triggered && seen[sqlite.AuthDelete]:
		return schema.EffectDelete
	case triggered:
		return schema.EffectUpdate
	case seen[sqlite.AuthDelete]:
		return p.scope(o, "delete", schema.EffectDelete, schema.EffectDeleteFiltered, schema.EffectDeleteAll)
	case seen[sqlite.AuthUpdate]:
		if keyword(p.Tokens, "replace") || keyword(tableDDL, "replace") {
			return schema.EffectUpdateOrReplace
		}
		return p.scope(o, "update", schema.EffectUpdate, schema.EffectUpdateFiltered, schema.EffectUpdateAll)
	case seen[sqlite.AuthInsert]:
		return schema.EffectInsert
	}
	// Includes the parent table of an index and host-owned create-only imports.
	return schema.EffectSchemaChange
}

func keyword(tokens []string, word string) bool {
	for _, t := range tokens {
		if schema.Fold(t) == word {
			return true
		}
	}
	return false
}

func (p *Plan) scope(o Object, verb string, unknown, filtered, all schema.WriteEffect) schema.WriteEffect {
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
				return filtered
			}
		}
	}
	return all
}
