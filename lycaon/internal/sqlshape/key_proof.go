package sqlshape

import "strings"

// projectedKey returns the column that the result shows as key. Its table is empty
// when there is none, or more than one.
func projectedKey(br *SelectBranch, scope rowScope, key string) ColumnRef {
	var projected ColumnRef
	found := false
	for _, item := range br.Columns {
		c, ok := item.Expr.(ColumnRef)
		name := item.Alias
		if item.Star {
			c, ok, name = ColumnRef{Table: item.TableStar, Column: key}, true, key
		} else if name == "" {
			name = c.Column
		}
		if !strings.EqualFold(name, key) {
			continue
		}
		if found {
			return ColumnRef{}
		}
		found = true
		if ok && strings.EqualFold(c.Column, key) {
			projected = scope.resolve(c)
		}
	}
	return projected
}

// The key must identify each table occurrence, including two uses of the
// same relation. A column projects a value only from its own table.
func proveKeyUniqueness(br *SelectBranch, keyCols []string, specs map[string]RelationSpec) (bool, KeyStability, KeyDisclosure) {
	scope := branchScope(br, specs)
	known := map[ColumnRef]bool{}
	for _, key := range keyCols {
		projected := projectedKey(br, scope, key)
		if projected.Table == "" {
			return false, "", ""
		}
		known[projected] = true
	}
	if len(br.GroupBy) > 0 {
		for _, group := range br.GroupBy {
			if !known[scope.resolve(group)] {
				return false, "", ""
			}
		}
		return true, KeyStable, KeyDisclosureHashed
	}
	scope.follow(known)
	if len(scope.tables) == 0 {
		return false, "", ""
	}
	stability := KeyStable
	disclosure := KeyDisclosureRetained
	for _, tr := range scope.tables {
		k, ok := scope.key(tr, known)
		if !ok {
			return false, "", ""
		}
		if k.Stability == KeyPositional {
			stability = KeyPositional
		}
		if k.Disclosure == KeyDisclosureHashed || k.Disclosure == "" {
			disclosure = KeyDisclosureHashed
		}
	}
	return true, stability, disclosure
}
