package sqlshape

import (
	"slices"
	"strings"
)

// The key must identify each table occurrence, including two uses of the
// same relation. A column projects a value only from its own table.
func proveKeyUniqueness(br *SelectBranch, keyCols []string, specs map[string]RelationSpec) (bool, KeyStability, KeyDisclosure) {
	tables := branchTables(br)
	resolve := func(c ColumnRef) ColumnRef {
		c.Table, c.Column = strings.ToLower(c.Table), strings.ToLower(c.Column)
		if c.Table != "" {
			return c
		}
		for _, tr := range tables {
			spec := specs[qualifiedReadKey(tr.Schema, tr.Name)]
			if len(tables) == 1 || slices.Contains(spec.Columns, c.Column) {
				if c.Table != "" {
					return ColumnRef{}
				}
				c.Table = tr.EffectiveName()
			}
		}
		return c
	}
	known := map[ColumnRef]bool{}
	for _, key := range keyCols {
		var projected ColumnRef
		for _, item := range br.Columns {
			c, ok := item.Expr.(ColumnRef)
			if item.Star || item.TableStar != "" {
				c, ok = ColumnRef{Table: item.TableStar, Column: key}, true
			}
			if !ok || !strings.EqualFold(c.Column, key) || item.Alias != "" && !strings.EqualFold(item.Alias, key) {
				continue
			}
			if projected.Table != "" {
				return false, "", ""
			}
			projected = resolve(c)
		}
		if projected.Table == "" {
			return false, "", ""
		}
		known[projected] = true
	}
	if len(br.GroupBy) > 0 {
		for _, group := range br.GroupBy {
			if !known[resolve(group)] {
				return false, "", ""
			}
		}
		return true, KeyStable, KeyDisclosureHashed
	}
	// Outer joins may produce many unmatched rows with the same nulls on
	// the right. Only the preserved side can identify the joined side.
	for changed := true; changed; {
		changed = false
		for _, join := range br.Joins {
			for _, term := range topLevelConjuncts(join.On) {
				eq, ok := term.(BinaryExpr)
				if !ok || eq.Op != "=" && eq.Op != "==" {
					continue
				}
				a, left := eq.Left.(ColumnRef)
				b, right := eq.Right.(ColumnRef)
				if !left || !right {
					continue
				}
				a, b = resolve(a), resolve(b)
				if a.Table == "" || b.Table == "" || known[a] == known[b] {
					continue
				}
				if known[b] {
					a, b = b, a
				}
				if join.Kind == "LEFT" && (b.Table != join.Table.EffectiveName() || a.Table == b.Table) {
					continue
				}
				known[b], changed = true, true
			}
		}
	}
	if len(tables) == 0 {
		return false, "", ""
	}
	stability := KeyStable
	disclosure := KeyDisclosureRetained
	for _, tr := range tables {
		spec, ok := specs[qualifiedReadKey(tr.Schema, tr.Name)]
		if !ok {
			return false, "", ""
		}
		matched := false
		for _, k := range spec.Keys {
			if len(k.Columns) > 0 && !slices.ContainsFunc(k.Columns, func(col string) bool {
				return !known[ColumnRef{Table: tr.EffectiveName(), Column: strings.ToLower(col)}]
			}) {
				matched = true
				if k.Stability == KeyPositional {
					stability = KeyPositional
				}
				if k.Disclosure == KeyDisclosureHashed || k.Disclosure == "" {
					disclosure = KeyDisclosureHashed
				}
				break
			}
		}
		if !matched {
			return false, "", ""
		}
	}
	return true, stability, disclosure
}
