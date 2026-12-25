package graph

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

var _ relation.Planner = (*Source)(nil)

func (s *Source) EditCapabilities(ctx context.Context) ([][]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.valid(ctx); err != nil {
		return nil, err
	}
	var out [][]any
	for _, lang := range slices.Sorted(maps.Keys(providers)) {
		d := providers[lang]
		for _, op := range []string{"rename", "references", "retarget"} {
			_, support, reason := d.edit(op)
			out = append(out, []any{lang, d.construct, op, support, reason})
		}
	}
	return out, nil
}

type location struct {
	path  string
	index int
}
type selection struct {
	docs    map[string]*document
	defs    map[string]binding
	nodes   map[string]binding
	calls   map[string]binding
	refs    map[string]binding
	replace map[location]location
	hunks   []relation.Hunk
}

func selectNodes(a *analysis) *selection {
	q := &selection{docs: map[string]*document{}, defs: map[string]binding{}, nodes: map[string]binding{}, calls: map[string]binding{}, refs: map[string]binding{}, replace: map[location]location{}}
	for _, d := range a.docs {
		q.docs[d.unit.file.Path] = d
		for i, id := range d.ids {
			q.nodes[id] = binding{doc: d, index: i}
		}
		for _, b := range d.definitions {
			q.defs[b.id()] = b
		}
	}
	for _, r := range a.rows["calls"] {
		q.calls[r[callSite].(string)] = q.defs[r[callCalleeID].(string)]
		q.refs[r[callSite].(string)] = q.nodes[r[callCalleeID].(string)]
	}
	for _, r := range a.rows["refs"] {
		if target, ok := r[refTarget].(string); ok {
			q.refs[r[refID].(string)] = q.nodes[target]
		}
	}
	return q
}

func (b binding) location() location { return location{b.doc.unit.file.Path, b.index} }

func refusal(reason string) (relation.Preview, error) { return relation.Preview{Reason: reason}, nil }

// Preview reads a pinned source and verifies a private overlay. No step opens
// an editor or publishes a file. The review owner must obtain its own bases.
func (s *Source) Preview(ctx context.Context, in relation.Intent) (relation.Preview, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.acquisition(ctx)
	if err != nil {
		return relation.Preview{}, err
	}
	if in.SnapshotID != s.id.SnapshotID || in.RootID != s.id.RootID {
		return refusal("stale_snapshot")
	}
	if in.PlanID == "" || in.OperationID == "" || (in.Rename != nil) == (len(in.Retarget) > 0) || len(in.Retarget) > 4096 {
		return refusal("invalid_selection")
	}
	if err := s.list(ctx); err != nil {
		return relation.Preview{}, err
	}
	if s.partial {
		return refusal("incomplete_inventory")
	}
	s.dropSubset()
	s.dropLive()
	s.dropIndex()
	before := NewSourceWithBudget(s.cache, overlay{View: s.view, files: s.inventory}, s.parser, s.transient)
	defer func() { _ = before.Close() }()
	required := []string{"calls", "imports"}
	for _, f := range s.inventory {
		if providers[f.Lang].scope == structural {
			required = append(required, "refs", "nodes")
			break
		}
	}
	if _, err := before.Load(ctx, required); err != nil {
		return relation.Preview{}, err
	}
	if err := before.charge(ctx, before.live.editBytes()); err != nil {
		return relation.Preview{}, err
	}
	q := selectNodes(before.live)
	var scoped location
	if !before.live.editable() {
		if in.Rename == nil {
			return refusal("incomplete_source")
		}
		target := q.defs[in.Rename.DefinitionID]
		if !q.privateTarget(before.live, target) {
			return refusal("incomplete_source")
		}
		scoped = target.location()
	}
	if in.Rename != nil {
		if !q.rename(before.live, *in.Rename) {
			return refusal("unsafe_rename")
		}
	} else {
		for _, request := range in.Retarget {
			if !q.retarget(request) {
				return refusal("unsafe_retarget")
			}
		}
	}
	if len(q.hunks) == 0 || len(q.hunks) > 4096 {
		return refusal("invalid_edits")
	}
	slices.SortFunc(q.hunks, func(a, b relation.Hunk) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Start, b.Start))
	})
	staged := overlay{View: s.view, files: slices.Clone(before.inventory), content: map[string]string{}}
	if !staged.apply(before.live, q.hunks) {
		return refusal("overlapping_or_stale")
	}
	after := NewSourceWithBudget(s.cache, staged, s.parser, s.transient)
	defer func() { _ = after.Close() }()
	if _, err := after.Load(s.freshScope(ctx), required); err != nil {
		return relation.Preview{}, err
	}
	if err := after.charge(ctx, after.live.editBytes()); err != nil {
		return relation.Preview{}, err
	}
	checked := selectNodes(after.live)
	for _, h := range q.hunks {
		if d := checked.docs[h.Path]; d == nil || d.unit.generated {
			return refusal("unsafe_rename")
		}
	}
	if !q.preserved(checked) {
		return refusal("binding_changed")
	}
	if scoped.path != "" {
		d := checked.docs[scoped.path]
		target := d.definitions[scoped.index]
		if target.name != in.Rename.NewName || !checked.privateTarget(after.live, target) {
			return refusal("incomplete_recheck")
		}
	} else if !after.live.editable() {
		return refusal("incomplete_recheck")
	}
	digest := sha256.New()
	enc := json.NewEncoder(digest)
	for _, value := range []any{s.id, s.bindingVersion(), in, q.hunks} {
		if err := enc.Encode(value); err != nil {
			return relation.Preview{}, err
		}
	}
	if err := s.valid(ctx); err != nil {
		return relation.Preview{}, err
	}
	return relation.Preview{Digest: hex.EncodeToString(digest.Sum(nil)), Hunks: q.hunks}, nil
}

func (a *analysis) editable() bool {
	if len(a.omissions) > 0 || len(a.rows["unresolved_calls"]) > 0 {
		return false
	}
	for _, c := range a.counts {
		if c.partial {
			return false
		}
	}
	return true
}
func (a *analysis) editBytes() int64 {
	var n int64
	for _, d := range a.docs {
		n += int64(384*len(d.unit.nodes) + 4*len(d.unit.text))
	}
	return n
}

type overlay struct {
	partial bool
	View
	files   []File
	content map[string]string
}

func (o overlay) Files(context.Context) ([]File, error) {
	if o.partial {
		return o.files, ErrInventoryPartial
	}
	return o.files, nil
}
func (o overlay) listed(f File) (File, bool) {
	for _, item := range o.files {
		if item.Path == f.Path {
			return item, item == f
		}
	}
	return File{}, false
}

func (o overlay) Read(ctx context.Context, f File) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	current, exact := o.listed(f)
	if !exact {
		return nil, ErrRevoked
	}
	if text, ok := o.content[f.Path]; ok {
		if err := o.Validate(ctx); err != nil {
			return nil, err
		}
		if int64(len(text)) > MaxFileBytes {
			return nil, ErrOversized
		}
		return []byte(text), nil
	}
	if current.Size > MaxFileBytes {
		if err := validateFile(ctx, o.View, f); err != nil {
			return nil, err
		}
		return nil, ErrOversized
	}
	return o.View.Read(ctx, f)
}

func (o overlay) Header(ctx context.Context, f File) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	current, exact := o.listed(f)
	if !exact {
		return nil, ErrRevoked
	}
	if text, ok := o.content[f.Path]; ok {
		if err := o.Validate(ctx); err != nil {
			return nil, err
		}
		return []byte(text[:min(len(text), MaxHeaderBytes)]), nil
	}
	if hv, ok := o.View.(HeaderView); ok {
		return hv.Header(ctx, f)
	}
	if current.Size > MaxFileBytes {
		if err := validateFile(ctx, o.View, f); err != nil {
			return nil, err
		}
		return nil, ErrOversized
	}
	data, err := o.View.Read(ctx, f)
	if err != nil {
		return nil, err
	}
	return data[:min(len(data), MaxHeaderBytes)], nil
}

func (o overlay) apply(a *analysis, edits []relation.Hunk) bool {
	if len(a.docs) != len(o.files) {
		return false
	}
	for k, d := range a.docs {
		if len(edits) == 0 {
			break
		}
		if d.unit.file.Path != edits[0].Path {
			continue
		}
		var b strings.Builder
		pos := 0
		for len(edits) > 0 && edits[0].Path == d.unit.file.Path {
			h := edits[0]
			if h.Start < pos || h.End > len(d.unit.text) || h.Start >= h.End || d.unit.text[h.Start:h.End] != h.Original {
				return false
			}
			b.WriteString(d.unit.text[pos:h.Start])
			b.WriteString(h.Replacement)
			pos = h.End
			edits = edits[1:]
		}
		b.WriteString(d.unit.text[pos:])
		if b.Len() > MaxFileBytes {
			return false
		}
		text := b.String()
		hash := sha256.Sum256([]byte(text))
		o.content[d.unit.file.Path] = text
		o.files[k].Digest = hex.EncodeToString(hash[:])
		o.files[k].Size = int64(len(text))
	}
	return len(edits) == 0
}

func (q *selection) preserved(after *selection) bool {
	if len(after.nodes) != len(q.nodes) || len(after.defs) != len(q.defs) || len(after.refs) != len(q.refs) || len(after.calls) != len(q.calls) {
		return false
	}
	for id, old := range q.nodes {
		other := after.docs[old.doc.unit.file.Path]
		if other == nil || old.index >= len(other.unit.nodes) {
			return false
		}
		n, next := old.doc.unit.nodes[old.index], other.unit.nodes[old.index]
		if n.Kind != next.Kind || n.Parent != next.Parent || n.Field != next.Field {
			return false
		}
		nextID := other.ids[old.index]
		if b, ok := q.refs[id]; ok {
			dest := b.location()
			if replacement, changed := q.replace[old.location()]; changed {
				dest = replacement
			}
			if target, ok := after.refs[nextID]; !ok || target.location() != dest {
				return false
			}
		}
	}
	return true
}
