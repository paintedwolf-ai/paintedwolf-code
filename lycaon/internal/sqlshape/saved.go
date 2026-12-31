package sqlshape

import "slices"

// SameDefinition compares only the columns this statement used. A rebuild
// or an extra unrelated column need not change a watch.
func (o SavedObject) SameDefinition(view bool, digest string, keys [][]string, columns map[string]string) bool {
	if o.View != view || o.Digest != digest || !slices.EqualFunc(o.Keys, keys, slices.Equal[[]string]) {
		return false
	}
	for name, definition := range o.Columns {
		if columns[name] != definition {
			return false
		}
	}
	return true
}

func (s SavedStatement) SameObjects(now []SavedObject) bool {
	return slices.EqualFunc(s.Objects, now, func(old, current SavedObject) bool {
		return old.Schema == current.Schema && old.Name == current.Name && old.Database == current.Database &&
			len(old.Columns) == len(current.Columns) && old.SameDefinition(current.View, current.Digest, current.Keys, current.Columns)
	})
}

// The analyzer deduplicates inputs, but the order of SQLite reads may vary.
func (s SavedStatement) SameInputs(now []RevisionInput) bool {
	if len(s.Inputs) != len(now) {
		return false
	}
	for _, input := range s.Inputs {
		if !slices.Contains(now, input) {
			return false
		}
	}
	return true
}
