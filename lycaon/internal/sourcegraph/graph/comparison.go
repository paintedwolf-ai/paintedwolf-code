package graph

import (
	"context"
	"errors"
	"maps"
	"slices"
)

// Evaluate history lazily, using the same authority and parser budget. IDs
// never cross snapshots without a correspondence row.
func (s *Source) compare(ctx context.Context, out rows) (bool, error) {
	for _, name := range historical {
		out[name] = nil
	}
	out["coverage"] = append([][]any(nil), out["coverage"]...)
	out["diagnostics"] = append([][]any(nil), out["diagnostics"]...)
	h, ok := s.view.(History)
	if !ok {
		comparisonDiagnostic(out, "history_unavailable")
		return true, nil
	}
	view, err := h.Base(ctx, ReadsPath)
	if err != nil {
		return classifyBaseError(ctx, out, err)
	}
	if view == nil {
		comparisonDiagnostic(out, "history_read_failed")
		return false, nil
	}
	id := view.Identity()
	if id.RootID != s.id.RootID || id.Visibility != s.id.Visibility {
		return false, ErrRevoked
	}
	if id.SnapshotID == s.id.SnapshotID {
		comparisonDiagnostic(out, "history_unavailable")
		return true, nil
	}
	defer func() {
		if s.base == nil {
			rollbackSlice(&s.historyReleases, 0)
		}
	}()
	base := NewSourceWithBudget(s.cache, view, s.parser, s.transient)
	snapshot, err := base.Load(s.freshScope(ctx), []string{"calls", "returns"})
	if err != nil {
		_ = base.Close()
		return false, err
	}
	s.historyReleases = append(s.historyReleases, func() { _ = base.Close() })
	out["base_calls"] = snapshot.Tables["calls"]
	for _, a := range []*analysis{base.live, s.live} {
		for _, d := range a.docs {
			if err := s.chargeTo(ctx, &s.historyReleases, int64(768*len(d.definitions)+128*len(d.unit.nodes))); err != nil {
				return false, err
			}
		}
	}
	before, after := declarationSets(base.live), declarationSets(s.live)
	complete := !s.live.partial("definitions", "files") && !base.live.partial("definitions", "files")
	moduleChanges(out, base.live, s.live, complete)
	complete = compareDeclarations(out, before, after, complete)
	valuesComplete := seedChanges(out, base.live, s.live)
	if !complete {
		out.add("diagnostics", "uncertain_declarations", "comparison", "changes", nil, nil, nil, nil, nil, nil, int64(1))
	}
	out.add("comparison", id.SnapshotID, s.id.SnapshotID, s.id.Label, bit(complete))
	for _, name := range historical {
		certain := complete
		if name == "changed_values" {
			certain = certain && valuesComplete
		}
		if name == "base_calls" {
			certain = certain && !base.live.partial("calls")
		}
		// Nothing is known to be missing, or the amount missing is unknown.
		var omitted any
		if certain {
			omitted = int64(0)
		}
		out.add("coverage", "", name, bit(certain), int64(len(out[name])), omitted)
	}
	if err := view.Validate(ctx); err != nil {
		return false, err
	}
	s.base = view
	s.baseDigest = snapshot.ContentDigest
	return true, nil
}

func classifyBaseError(ctx context.Context, out rows, err error) (bool, error) {
	switch {
	case errors.Is(err, ErrRevoked):
		return false, err
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return false, err
	case ctx.Err() != nil:
		return false, ctx.Err()
	case errors.Is(err, ErrNoHistory):
		comparisonDiagnostic(out, "history_unavailable")
		return true, nil
	case errors.Is(err, ErrHistoryOutsideFolder):
		comparisonDiagnostic(out, "history_outside_folder")
		return true, nil
	case errors.Is(err, ErrLimit):
		comparisonDiagnostic(out, "resource_limit")
		return false, nil
	case errors.Is(err, ErrHistoryWithheld):
		comparisonDiagnostic(out, "history_withheld")
		return false, nil
	default:
		comparisonDiagnostic(out, "history_read_failed")
		return false, nil
	}
}

func comparisonDiagnostic(r rows, reason string) {
	for _, name := range historical {
		r.add("coverage", "", name, int64(0), int64(0), nil)
		r.add("diagnostics", reason, "comparison", name, nil, nil, nil, nil, nil, nil, int64(1))
	}
}

func declarationSets(a *analysis) map[string][]binding {
	out := make(map[string][]binding)
	for _, d := range a.docs {
		for i := 1; i < len(d.unit.nodes); i++ {
			if b, ok := d.definitions[i]; ok {
				k := fingerprint(d.unit.file.Path, b.kind, b.qualified)
				out[k] = append(out[k], b)
			}
		}
	}
	return out
}

// Identical authorized inputs share a grammar generation. Repeated names can
// only inherit their ordinal identity when the whole file and every projected
// declaration span agree. One changed byte invalidates this shortcut.
func sameDeclarations(old, next []binding) bool {
	if len(old) != len(next) || len(old) == 0 {
		return false
	}
	for i, b := range old {
		n := next[i]
		if b.doc.unit.file != n.doc.unit.file || b.index != n.index || b.doc.unit.nodes[b.index] != n.doc.unit.nodes[n.index] || b.name != n.name {
			return false
		}
	}
	return true
}

func compareDeclarations(out rows, before, after map[string][]binding, complete bool) bool {
	paired := map[string]bool{}
	certain := complete
	// First match stable declaration ancestry. A repeated qualified name
	// requires a separate signature proof and cannot be paired by its order.
	for _, k := range slices.Sorted(maps.Keys(before)) {
		old, next := before[k], after[k]
		if len(old) > 1 && sameDeclarations(old, next) {
			for i, b := range old {
				paired[b.id()] = true
				paired[next[i].id()] = true
				out.add("definition_pairs", b.id(), next[i].id(), "matched")
			}
			delete(before, k)
			delete(after, k)
			continue
		}
		if len(old) != 1 || len(next) > 1 {
			certain = false
			for _, b := range old {
				change(out, b, binding{}, "uncertain", "ambiguous")
			}
			for _, b := range next {
				change(out, binding{}, b, "uncertain", "ambiguous")
			}
			delete(before, k)
			delete(after, k)
			continue
		}
		if len(next) == 0 {
			continue
		}
		b, r := old[0], next[0]
		if b.doc.unit.nodes[b.index].Kind != r.doc.unit.nodes[r.index].Kind {
			certain = false
			change(out, b, r, "uncertain", "different_construct")
		} else {
			paired[b.id()] = true
			paired[r.id()] = true
			out.add("definition_pairs", b.id(), r.id(), "matched")
			if b.doc.unit.raw(b.index) != r.doc.unit.raw(r.index) {
				change(out, b, r, "modified", "matched")
			}
		}
		delete(before, k)
		delete(after, k)
	}
	// A move preserves the complete declaration. A rename preserves the
	// surrounding declaration bytes and ancestry, excluding only the name.
	if complete {
		for _, kind := range []string{"moved", "renamed"} {
			left, right := signatures(before, kind, paired), signatures(after, kind, paired)
			for _, key := range slices.Sorted(maps.Keys(left)) {
				l, r := left[key], right[key]
				if len(l) == 0 || len(r) == 0 {
					continue
				}
				if len(l) != 1 || len(r) != 1 {
					certain = false
					for _, k := range l {
						change(out, before[k][0], binding{}, "uncertain", "ambiguous")
						delete(before, k)
					}
					for _, k := range r {
						change(out, binding{}, after[k][0], "uncertain", "ambiguous")
						delete(after, k)
					}
					continue
				}
				b, n := before[l[0]][0], after[r[0]][0]
				out.add("definition_pairs", b.id(), n.id(), kind)
				change(out, b, n, kind, "matched")
				delete(before, l[0])
				delete(after, r[0])
			}
		}
	}
	for _, k := range slices.Sorted(maps.Keys(before)) {
		for _, b := range before[k] {
			if complete {
				change(out, b, binding{}, "removed", "unmatched")
			} else {
				change(out, b, binding{}, "uncertain", "missing")
			}
		}
	}
	for _, k := range slices.Sorted(maps.Keys(after)) {
		for _, b := range after[k] {
			if complete && len(after[k]) == 1 {
				change(out, binding{}, b, "added", "unmatched")
			} else {
				certain = false
				change(out, binding{}, b, "uncertain", "ambiguous")
			}
		}
	}
	return certain
}

func signatures(groups map[string][]binding, kind string, paired map[string]bool) map[string][]string {
	result := map[string][]string{}
	for _, k := range slices.Sorted(maps.Keys(groups)) {
		if len(groups[k]) != 1 {
			continue
		}
		b := groups[k][0]
		d := b.doc
		enclosing := d.owner[b.index]
		if b.kind != "function" || enclosing != 0 && (kind != "renamed" || !paired[d.ids[enclosing]]) {
			continue
		}
		n := d.unit.nodes[b.index]
		key := fingerprint(d.unit.file.Lang, n.Kind, b.name, d.unit.raw(b.index))
		if kind == "renamed" {
			if b.at.node == 0 || b.at.start < n.Start || b.at.end > n.End {
				continue
			}
			key = fingerprint(d.unit.file.Lang, d.unit.file.Path, d.definitions[enclosing].qualified, n.Kind, d.unit.text[n.Start:b.at.start], d.unit.text[b.at.end:n.End])
		}
		result[key] = append(result[key], k)
	}
	return result
}

func change(out rows, old, new binding, kind, state string) {
	var oldID, newID, oldName, oldPath, newPath, oldLine, newLine any
	name := new.qualified
	if old.doc != nil {
		oldID, oldName, oldPath, oldLine = old.id(), old.qualified, old.doc.unit.file.Path, int64(old.doc.unit.nodes[old.index].Line)
		if name == "" {
			name = old.qualified
		}
	}
	if new.doc != nil {
		newID, newPath, newLine = new.id(), new.doc.unit.file.Path, int64(new.doc.unit.nodes[new.index].Line)
	}
	id := fingerprint(kind, name, old.qualified)
	if new.doc != nil {
		id = fingerprint(id, new.id())
	} else {
		id = fingerprint(id, old.id())
	}
	out.add("changes", id, kind, name, newPath, newLine, oldID, newID, oldName, oldPath, oldLine, state)
}

// History and private preview overlays are different generations even when
// individual file digests match. They cannot inherit a pending live parse.
func (s *Source) freshScope(ctx context.Context) context.Context {
	if scoped, ok := s.parser.(interface {
		FreshScope(context.Context) context.Context
	}); ok {
		return scoped.FreshScope(ctx)
	}
	return ctx
}
