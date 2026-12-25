package graph

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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

func refusal(reason relation.ReviewReason, targets ...string) (relation.Preview, error) {
	return relation.Preview{Reason: reason, RefusedTargets: targets}, nil
}

// Preview reads a pinned source and verifies a private overlay. No step opens
// an editor or publishes a file. The review owner must obtain its own bases.
func (s *Source) Preview(ctx context.Context, in relation.Intent) (relation.Preview, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.acquisition(ctx)
	if err != nil {
		return relation.Preview{}, err
	}
	// The reading that a request was written against is over. Its sources say
	// whether it still means the same.
	if in.RootID != s.id.RootID || in.PlanID == "" || in.OperationID == "" || (len(in.Rename) > 0) == (len(in.Retarget) > 0) || len(in.Rename)+len(in.Retarget) > 4096 {
		return relation.Preview{}, errors.New("invalid edit intent")
	}
	if err := s.list(ctx); err != nil {
		return relation.Preview{}, err
	}
	if len(in.SourceDigests) > 0 {
		if moved := movedSourcePaths(in.SourceDigests, s.inventory); len(moved) > 0 {
			return relation.Preview{Reason: relation.ReasonSourceChanged, MovedSources: moved}, nil
		}
	} else if in.SnapshotID != s.id.SnapshotID {
		return refusal(relation.ReasonStaleSnapshot)
	}
	if s.partial {
		return refusal(relation.ReasonIncompleteInventory)
	}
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
	// Where the project cannot be followed as a whole, each target must be
	// provably private to its own class.
	scoped := map[location]string{}
	if !before.live.editable() {
		if len(in.Rename) == 0 {
			return refusal(relation.ReasonIncompleteSource)
		}
		var open []string
		for _, request := range in.Rename {
			target := q.defs[request.DefinitionID]
			if !q.privateTarget(before.live, target) {
				open = append(open, request.DefinitionID)
				continue
			}
			scoped[target.location()] = request.NewName
		}
		if len(open) > 0 {
			return refusal(relation.ReasonIncompleteSource, open...)
		}
	}
	// One target that cannot be changed refuses all of them, and every such
	// target is named.
	if unsafe := q.renameAll(before.live, in.Rename); len(unsafe) > 0 {
		return refusal(relation.ReasonUnsafeRename, unsafe...)
	}
	var unsafe []string
	for _, request := range in.Retarget {
		if !q.retarget(request) {
			unsafe = append(unsafe, request.SiteID)
		}
	}
	if len(unsafe) > 0 {
		return refusal(relation.ReasonUnsafeRetarget, unsafe...)
	}
	slices.SortFunc(q.hunks, func(a, b relation.Hunk) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Start, b.Start))
	})
	staged := overlay{View: s.view, files: slices.Clone(before.inventory), content: map[string]string{}}
	if err := staged.apply(before.live, q.hunks); errors.Is(err, errResultTooLarge) {
		return refusal(relation.ReasonResultTooLarge)
	} else if err != nil {
		return relation.Preview{}, err
	}
	after := NewSourceWithBudget(s.cache, staged, s.parser, s.transient)
	defer func() { _ = after.Close() }()
	if _, err := after.Load(s.freshScope(ctx), required); err != nil {
		return relation.Preview{}, err
	}
	if err := after.charge(ctx, after.live.editBytes()); err != nil {
		return relation.Preview{}, err
	}
	for _, gap := range after.live.omissions {
		if gap.reason == "resource_limit" {
			return refusal(relation.ReasonResultTooLarge)
		}
	}
	if len(after.live.omissions) > 0 {
		return refusal(relation.ReasonIncompleteRecheck)
	}
	checked := selectNodes(after.live)
	if !q.preserved(checked) {
		return refusal(relation.ReasonBindingChanged)
	}
	for at, name := range scoped {
		target := checked.docs[at.path].definitions[at.index]
		if target.name != name || !checked.privateTarget(after.live, target) {
			return refusal(relation.ReasonIncompleteRecheck)
		}
	}
	if len(scoped) == 0 && !after.live.editable() {
		return refusal(relation.ReasonIncompleteRecheck)
	}
	digest := sha256.New()
	enc := json.NewEncoder(digest)
	for _, value := range []any{s.rowRoot(), s.bindingVersion(), in, q.hunks} {
		if err := enc.Encode(value); err != nil {
			return relation.Preview{}, err
		}
	}
	if err := s.valid(ctx); err != nil {
		return relation.Preview{}, err
	}
	return relation.Preview{Digest: hex.EncodeToString(digest.Sum(nil)), Hunks: q.hunks}, nil
}

// holds reports whether everything the request names is in this reading.
func (q *selection) holds(in relation.Intent) bool {
	if in.Rename != nil {
		_, ok := q.defs[in.Rename.DefinitionID]
		return ok
	}
	for _, request := range in.Retarget {
		_, site := q.nodes[request.SiteID]
		_, next := q.defs[request.ReplacementID]
		if !site || !next {
			return false
		}
	}
	return true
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
func (o overlay) Read(ctx context.Context, f File) ([]byte, error) {
	if text, ok := o.content[f.Path]; ok {
		return []byte(text), nil
	}
	return o.View.Read(ctx, f)
}

var (
	errResultTooLarge = errors.New("edited file exceeds the analysis limit")
	errEditMismatch   = errors.New("edits do not match the analyzed source")
)

func (o overlay) apply(a *analysis, edits []relation.Hunk) error {
	if len(a.docs) != len(o.files) {
		return errEditMismatch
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
				return errEditMismatch
			}
			b.WriteString(d.unit.text[pos:h.Start])
			b.WriteString(h.Replacement)
			pos = h.End
			edits = edits[1:]
		}
		b.WriteString(d.unit.text[pos:])
		if b.Len() > MaxFileBytes {
			return errResultTooLarge
		}
		text := b.String()
		hash := sha256.Sum256([]byte(text))
		o.content[d.unit.file.Path] = text
		o.files[k].Digest = hex.EncodeToString(hash[:])
		o.files[k].Size = int64(len(text))
	}
	if len(edits) != 0 {
		return errEditMismatch
	}
	return nil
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

func movedSourcePaths(pinned map[string]string, inventory []File) []string {
	current := make(map[string]string, len(inventory))
	for _, f := range inventory {
		current[f.Path] = f.Digest
	}
	var moved []string
	for _, path := range slices.Sorted(maps.Keys(pinned)) {
		if want := pinned[path]; want == "" || current[path] != want {
			moved = append(moved, path)
		}
	}
	return moved
}
