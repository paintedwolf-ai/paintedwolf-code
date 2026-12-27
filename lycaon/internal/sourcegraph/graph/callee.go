package graph

import (
	"context"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

var _ relation.CalleeSource = (*Source)(nil)

type moduleView struct {
	writes      pythonMutations
	byTarget    rows
	projections map[string]rows
	other       []File
	docs        []*moduleSummary
	exports     map[externalName]*namedPoint
	modules     map[string]*moduleSummary
	omissions   []omission
	visited     int
	moduleIndex moduleIndex
	incomplete  bool
}

func (s *Source) moduleInventory(ctx context.Context) error {
	if s.compact != nil {
		return nil
	}
	mark := len(s.releases)
	defer func() {
		if s.compact == nil {
			s.rollback(mark)
		}
	}()
	if err := s.charge(ctx, int64(1024*len(s.inventory))); err != nil {
		return err
	}
	v := &moduleView{projections: map[string]rows{}, exports: map[externalName]*namedPoint{}, modules: map[string]*moduleSummary{}, moduleIndex: s.modules}
	if err := s.streamModules(ctx, v); err != nil {
		return err
	}
	for _, gap := range v.omissions {
		names, ok := v.moduleIndex.moduleNames(gap.file)
		if !ok {
			v.incomplete = true
			continue
		}
		for _, name := range names {
			v.modules[name] = nil
		}
	}
	visited := v.visited
	if visited < 0 {
		return ErrLimit
	}
	s.cache.mu.Lock()
	s.cache.stats.GraphVisited += uint64(visited)
	s.cache.mu.Unlock()
	s.compact = v
	return nil
}

// LoadCallee accepts only a solver-proven literal equality. For large
// Python inventories, stream per-file lowering and bind imports once the
// full module set is known. A skipped module cannot create uniqueness.
func (s *Source) LoadCallee(ctx context.Context, tables []string, name string) (relation.Snapshot, error) {
	if len(tables) != 1 || tables[0] != "calls" || name == "" {
		return relation.Snapshot{}, ErrSyntax
	}
	s.mu.Lock()
	parent := ctx
	ctx, err := s.acquisition(ctx)
	if err != nil {
		s.mu.Unlock()
		return relation.Snapshot{}, err
	}
	if err := s.list(ctx); err != nil {
		s.mu.Unlock()
		return relation.Snapshot{}, err
	}
	if !s.canProject(tables) {
		s.mu.Unlock()
		return s.Load(parent, tables)
	}
	defer s.mu.Unlock()
	return s.project(ctx, tables, name)
}

func (s *Source) canProject(tables []string) bool {
	if len(s.inventory) < 32 {
		return false
	}
	for _, table := range tables {
		if table != "calls" && table != "definitions" {
			return false
		}
	}
	candidates := 0
	for _, f := range s.inventory {
		if f.Lang == "python" {
			candidates++
			if candidates >= 32 {
				return true
			}
		}
	}
	return false
}

func (s *Source) project(ctx context.Context, tables []string, name string) (relation.Snapshot, error) {
	if err := s.moduleInventory(ctx); err != nil {
		return relation.Snapshot{}, err
	}
	requested := demand{}
	for _, table := range tables {
		requested[table] = true
	}
	which := "definitions"
	if requested["calls"] {
		which = "calls"
		if requested["definitions"] {
			which = "both"
		}
	}
	if ready := s.compact.projections[which]; ready != nil {
		return s.filter(ctx, ready, name)
	}
	mark := len(s.releases)
	defer func() {
		if s.compact.projections[which] == nil {
			s.rollback(mark)
		}
	}()
	a := newAnalysis(rows{}, requested)
	for table := range requested {
		a.rows[table] = nil
	}
	a.files(s.inventory, s.partial, s.modules)
	for _, gap := range s.compact.omissions {
		a.omit(gap.file, gap.reason)
	}
	root := fingerprint(s.id.RootID, s.id.Visibility, s.id.SnapshotID, s.version)
	for _, m := range s.compact.docs {
		if err := ctx.Err(); err != nil {
			return relation.Snapshot{}, err
		}
		for rel := range requested {
			a.counts[scope{m.file.Path, rel}] = tally{count: int64(m.nodes)}
		}
		prefix := filePrefix(root, m.file)
		if requested["definitions"] {
			if err := s.charge(ctx, int64(512*len(m.defs))); err != nil {
				return relation.Snapshot{}, err
			}
			for _, b := range m.defs {
				a.definition(nodeID(prefix, b.index, b.node), b.name, b.qualified, b.kind, m.file, b.node)
			}
		}
		if m.recovered {
			a.omit(m.file, "parse_recovery")
			continue
		}
		if !requested["calls"] {
			continue
		}
		unresolved := m.unresolved
		for _, site := range m.calls {
			var target *namedPoint
			targetPrefix := prefix
			if site.target >= 0 {
				target = &m.defs[site.target]
			} else if other := s.compact.modules[site.external.target.module]; other != nil && !s.partial && !s.compact.incomplete && site.external.eligible(m.module, s.compact.pythonModule) {
				target = s.compact.exports[site.external.target]
				if site.external.child && target != nil && !childFunction(target.node, target.kind) {
					target = nil
				}
				if target != nil {
					targetPrefix = filePrefix(root, other.file)
				}
			}
			if target == nil || target.kind != "function" {
				unresolved++
				continue
			}

			if err := s.charge(ctx, 1024); err != nil {
				return relation.Snapshot{}, err
			}
			owner := m.defs[site.owner]
			n := site.node
			id := nodeID(prefix, site.index, n)
			if site.returned == nil {
				a.gap(m.file, "calls", "unknown_result_use", "resolution", int64(n.Line), int64(n.Column), id)
			}
			a.emit("calls", owner.qualified, target.qualified, m.file.Path, int64(n.Line), site.returned, id, nodeID(prefix, owner.index, owner.node), nodeID(targetPrefix, target.index, target.node), int64(n.Column), site.use, m.file.Lang)
		}
		// One row per site keeps the unresolved count without retaining sites.
		for range unresolved {
			a.gap(m.file, "calls", "unbounded_dispatch", "resolution", nil, nil, nil)
		}
	}
	if len(s.compact.other) > 0 {
		if err := s.coldFiles(ctx, a, s.compact.other); err != nil {
			return relation.Snapshot{}, err
		}
		if err := a.resolve(ctx); err != nil {
			return relation.Snapshot{}, err
		}
	}
	a.finish()
	s.compact.projections[which] = a.rows
	return s.filter(ctx, a.rows, name)
}

func (s *Source) filter(ctx context.Context, ready rows, name string) (relation.Snapshot, error) {
	if name != "" {
		if s.compact.byTarget == nil {
			mark := len(s.releases)
			if err := s.charge(ctx, int64(512+len(ready["calls"])*256)); err != nil {
				return relation.Snapshot{}, err
			}
			projected := make(rows)
			for _, row := range ready["calls"] {
				if err := ctx.Err(); err != nil {
					s.rollback(mark)
					return relation.Snapshot{}, err
				}
				target := row[callCallee].(string)
				projected[target] = append(projected[target], row)
			}
			s.compact.byTarget = projected
		}
		ready = rows{"calls": s.compact.byTarget[name], "coverage": ready["coverage"], "diagnostics": ready["diagnostics"]}
	}
	if err := s.valid(ctx); err != nil {
		return relation.Snapshot{}, err
	}
	return s.snapshot(ready, true, false), nil
}
