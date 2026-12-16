package repomap

import (
	"sort"

	"github.com/lycaon/lycaon/internal/filekind"
)

// CallableChangeKind classifies a net callable change between revisions.
type CallableChangeKind string

const (
	CallableRemoved          CallableChangeKind = "removed"
	CallableSignatureChanged CallableChangeKind = "signature_changed"
	CallableBodyChanged      CallableChangeKind = "body_changed"
	CallableCreated          CallableChangeKind = "created"
)

// CallableChange is one unambiguous net change to a callable declaration.
type CallableChange struct {
	Kind   CallableChangeKind
	Name   string // old name on removal, shared name on signature/body change, new name on creation
	Scope  string
	Decl   string // "function", "method", "constructor"
	Before *CallableFact
	After  *CallableFact
}

// DiffCallables compares before and after callable facts for one file revision
// pair and returns unambiguous net changes (removals, signature changes, body
// changes, and newly created declarations). Duplicate keys in the same scope
// are treated as ambiguous and suppressed.
func DiffCallables(lang string, before, after []CallableFact) []CallableChange {
	type declKey struct {
		scope string
		kind  string
		name  string
	}
	keyOf := func(f CallableFact) declKey {
		return declKey{
			scope: f.Scope,
			kind:  f.Kind,
			name:  filekind.NormalizeIdentifier(lang, f.Name),
		}
	}
	beforeMap := make(map[declKey][]CallableFact, len(before))
	for _, f := range before {
		k := keyOf(f)
		beforeMap[k] = append(beforeMap[k], f)
	}
	afterMap := make(map[declKey][]CallableFact, len(after))
	for _, f := range after {
		k := keyOf(f)
		afterMap[k] = append(afterMap[k], f)
	}

	var changes []CallableChange
	for k, bList := range beforeMap {
		if len(bList) != 1 {
			continue // ambiguous duplicate key in before
		}
		b := bList[0]
		aList, exists := afterMap[k]
		if !exists {
			bCopy := b
			changes = append(changes, CallableChange{
				Kind:   CallableRemoved,
				Name:   b.Name,
				Scope:  b.Scope,
				Decl:   b.Kind,
				Before: &bCopy,
			})
			continue
		}
		if len(aList) != 1 {
			continue // ambiguous duplicate key in after
		}
		a := aList[0]
		if b.HeaderHash != a.HeaderHash {
			bCopy, aCopy := b, a
			changes = append(changes, CallableChange{
				Kind:   CallableSignatureChanged,
				Name:   a.Name,
				Scope:  a.Scope,
				Decl:   a.Kind,
				Before: &bCopy,
				After:  &aCopy,
			})
		} else if b.BodyHash != a.BodyHash {
			bCopy, aCopy := b, a
			changes = append(changes, CallableChange{
				Kind:   CallableBodyChanged,
				Name:   a.Name,
				Scope:  a.Scope,
				Decl:   a.Kind,
				Before: &bCopy,
				After:  &aCopy,
			})
		}
	}
	for k, aList := range afterMap {
		if len(aList) != 1 {
			continue
		}
		if _, exists := beforeMap[k]; exists {
			continue
		}
		a := aList[0]
		aCopy := a
		changes = append(changes, CallableChange{
			Kind:  CallableCreated,
			Name:  a.Name,
			Scope: a.Scope,
			Decl:  a.Kind,
			After: &aCopy,
		})
	}
	sort.Slice(changes, func(i, j int) bool {
		if changes[i].Kind != changes[j].Kind {
			return callableChangeOrder(changes[i].Kind) < callableChangeOrder(changes[j].Kind)
		}
		if changes[i].Scope != changes[j].Scope {
			return changes[i].Scope < changes[j].Scope
		}
		return changes[i].Name < changes[j].Name
	})
	return changes
}

func callableChangeOrder(k CallableChangeKind) int {
	switch k {
	case CallableRemoved:
		return 0
	case CallableSignatureChanged:
		return 1
	case CallableBodyChanged:
		return 2
	case CallableCreated:
		return 3
	default:
		return 4
	}
}
