package shell

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/evidence"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

type Source struct {
	Root, Snapshot, Relation, Reason, Digest string
}
type proof map[[3]string]Source

func (r *Result) recordSources(p proof) string {
	sources := p.ordered()
	r.Evidence = append(r.Evidence, sources...)
	reason := firstGap(slices.Values(sources))
	r.IncompleteEvidence = r.IncompleteEvidence || reason != ""
	return reason
}

func (p proof) add(src Source) {
	key := [3]string{src.Root, src.Snapshot, src.Relation}
	if old, ok := p[key]; ok && old.Reason != "" {
		src.Reason = old.Reason
	}
	p[key] = src
}
func (p proof) merge(in proof) {
	for _, src := range in {
		p.add(src)
	}
}
func (p proof) ordered() []Source {
	keys := slices.SortedFunc(maps.Keys(p), func(a, b [3]string) int { return slices.Compare(a[:], b[:]) })
	list := make([]Source, 0, len(keys))
	for _, key := range keys {
		list = append(list, p[key])
	}
	return list
}

// Reporting uses ordered sources. A boolean-only decision needs no sort.
func (p proof) incomplete() bool { return firstGap(maps.Values(p)) != "" }

func firstGap(sources iter.Seq[Source]) string {
	for src := range sources {
		if src.Reason != "" {
			return src.Reason
		}
	}
	return ""
}
func (p proof) roots(main string) []string {
	ids := map[string]bool{main: true}
	for _, src := range p {
		ids[src.Root] = true
	}
	return slices.Sorted(maps.Keys(ids))
}
func (s *workspaceStore) authorize(ctx context.Context, p proof) error {
	return classify(UnknownObject, s.in.Broker.Guard(ctx, p.roots(s.leases["main"].RootID), func() error { return nil }))
}

func (s *session) resolveRecordCoverageAliases(db string) ([]string, bool, error) {
	if db != "" {
		if !s.store.policy.Schemas[db] {
			return nil, false, fail(UnknownObject, "unknown schema")
		}
		if s.records.HasBoundTable(db, "coverage") {
			return []string{db}, true, nil
		}
		return nil, false, nil
	}
	aliases := s.records.BoundTableAliases("coverage")
	if len(aliases) == 0 {
		return nil, false, nil
	}
	if s.records.HasBoundTable("main", "coverage") {
		return []string{"main"}, true, nil
	}
	if s.store.policy.Object("", "coverage").Kind == schema.Graph {
		return nil, false, nil
	}
	return aliases, true, nil
}

func (s *session) mergeCoverageReads(deps proof) error {
	for _, cov := range s.records.StatementCoverageReads() {
		if cov.RootID == "" {
			return fail(UnknownObject, "unresolved coverage authority")
		}
		deps.add(Source{Root: cov.RootID, Snapshot: cov.Snapshot, Relation: string(cov.Entry.Relation)})
	}
	return nil
}
func (s *workspaceStore) objects(ctx context.Context, db, name string) (proof, error) {
	return s.objectEvidence(ctx, db, name, true)
}

func (s *workspaceStore) objectEvidence(ctx context.Context, db, name string, expand bool) (proof, error) {
	if db == schema.CatalogSchema {
		return nil, nil
	}
	if !s.policy.Schemas[db] {
		return nil, errors.New("unknown schema")
	}
	result := proof{}
	if db != "temp" {
		result.add(Source{Root: s.leases[db].RootID, Relation: "workspace"})
	}
	var data, kind string
	err := s.c.QueryRowContext(ctx, "SELECT evidence,kind FROM "+quote(db)+".howl_objects WHERE name=?", name).Scan(&data, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	var records []Source
	if err := json.Unmarshal([]byte(data), &records); err != nil || records == nil || len(records) == 0 && db != "temp" {
		return nil, errors.New("invalid workspace evidence")
	}
	for _, src := range records {
		if src.Root == "" {
			return nil, errors.New("missing source identity")
		}
		result.add(src)
	}
	if expand {
		switch kind {
		case "view":
			if err := s.viewEvidence(ctx, db, name, result); err != nil {
				return nil, err
			}
		case "index":
			var parent string
			if err := s.c.QueryRowContext(ctx, "SELECT tbl_name FROM "+quote(db)+".sqlite_schema WHERE name=? COLLATE NOCASE AND type='index'", name).Scan(&parent); err != nil {
				return nil, err
			}
			sources, err := s.objectEvidence(ctx, db, parent, false)
			if err != nil {
				return nil, err
			}
			result.merge(sources)
		}
	}
	return result, nil
}

// Preparing all columns expands nested views through SQLite without
// executing graph scans. Re-evaluate metadata privileges after a base table
// acquires new provenance, even if no columns of this view are read.
func (s *workspaceStore) viewEvidence(ctx context.Context, db, name string, deps proof) error {
	text := "SELECT * FROM " + quote(db) + "." + quote(name) + " LIMIT 0"
	plan, err := s.policy.Compile(s.c, text, []string{"SELECT"})
	if err != nil {
		return err
	}
	if db == "main" && s.tracing != nil {
		used := map[string]bool{}
		for o := range plan.Reads {
			if (o.DB == "main" || o.DB == "") && s.policy.Object(o.DB, o.Name).Kind == schema.Graph {
				used[o.Name] = true
			}
		}
		s.tracing.views[schema.Fold(name)] = used
	}
	for o := range plan.Reads {
		if o.DB == schema.CatalogSchema {
			return errors.New("catalog view denied")
		}
		for alias := range s.policy.Schemas {
			if alias == schema.CatalogSchema || o.DB != "" && o.DB != alias {
				continue
			}
			src, err := s.objectEvidence(ctx, alias, o.Name, false)
			if err != nil {
				return err
			}
			deps.merge(src)
		}
	}
	return s.authorize(ctx, deps)
}

func (s *session) dependencies(ctx context.Context, p *admit.Plan) (proof, error) {
	deps := proof{}
	s.unresolved, s.limited, s.unscoped = 0, 0, false
	demands := map[string][]string{}
	reads := maps.Clone(p.Reads)
	for o := range p.Writes {
		if _, ok := reads[o]; !ok {
			reads[o] = nil
		}
	}
	catalog, capabilities, plans := false, false, false
	metadataOnly := p.Explain != 0 || strings.EqualFold(p.Tokens[0], "pragma")
	if !metadataOnly && !p.DDL && len(p.Writes) == 0 {
		s.store.tracing = &viewTrace{views: map[string]map[string]bool{}, graph: map[string]Source{}}
	}
	for o := range reads {
		if !metadataOnly && (o.DB == schema.CatalogSchema || o.DB == "") && s.store.policy.Objects[schema.CatalogSchema+"."+o.Name].Kind == schema.Catalog {
			switch o.Name {
			case "edit_plans", "edit_hunks":
				plans = true
			case "edit_capabilities":
				capabilities = true
			default:
				catalog = true
			}
		}
		if o.DB == schema.CatalogSchema {
			continue
		}
		if o.Name == "coverage" {
			aliases, isRecordCov, err := s.resolveRecordCoverageAliases(o.DB)
			if err != nil {
				return nil, err
			}
			if isRecordCov {
				for _, alias := range aliases {
					l, ok := s.store.leases[alias]
					if !ok || l.RootID == "" {
						return nil, fail(UnknownObject, "unresolved coverage authority")
					}
					deps.add(Source{Root: l.RootID, Snapshot: s.records.ReadSnapshot(alias), Relation: o.Name})
				}
				for _, cov := range s.records.SessionCoverage() {
					if cov.RootID == "" {
						return nil, fail(UnknownObject, "unresolved coverage authority")
					}
					deps.add(Source{Root: cov.RootID, Snapshot: cov.Snapshot, Relation: string(cov.Entry.Relation)})
				}
				continue
			}
		}
		if s.store.policy.Object(o.DB, o.Name).Kind == schema.Record {
			// A record relation is read by its cursor; planning reads nothing.
			// Persistable relations read from the records entry belong to the
			// destination root so any reader of that root can read their lineage.
			rel, hasRel := recordrelations.Lookup(o.Name)
			mainLease := s.store.leases["main"]
			for alias, l := range s.store.leases {
				if o.DB == "" || o.DB == alias {
					rootID := l.RootID
					if l.Records && hasRel && rel.Persistable && mainLease != nil && !mainLease.Records {
						rootID = mainLease.RootID
					}
					deps.add(Source{Root: rootID, Snapshot: s.records.ReadSnapshot(alias), Relation: o.Name})
				}
			}
			continue
		}
		if s.store.policy.Object(o.DB, o.Name).Kind == schema.Graph {
			if metadataOnly {
				for alias, l := range s.store.leases {
					if o.DB == "" || o.DB == alias {
						deps.add(Source{Root: l.RootID, Relation: "workspace"})
					}
				}
				continue
			}
			demands[o.DB] = append(demands[o.DB], o.Name)
			continue
		}
		for db := range s.store.policy.Schemas {
			if db == schema.CatalogSchema || o.DB != "" && o.DB != db {
				continue
			}
			src, err := s.store.objects(ctx, db, o.Name)
			if err != nil {
				return nil, err
			}
			deps.merge(src)
		}
	}
	if schema.IntentRequiresSnapshot(p.Intent) && !slices.Contains(demands["main"], "snapshot") {
		demands["main"] = append(demands["main"], "snapshot")
	}
	if catalog || capabilities || plans {
		s.store.tracing = nil
	}
	if err := s.store.refreshEdits(ctx, capabilities, plans); err != nil {
		return nil, err
	}
	if catalog {
		if err := s.store.refresh(ctx, deps); err != nil {
			return nil, err
		}
	}
	if err := s.store.authorize(ctx, deps); err != nil {
		return nil, err
	}
	scope := evidence.Recognize(p, s.bindings)
	for alias, names := range demands {
		lease := s.store.leases[alias]
		if err := validLease(ctx, lease); err != nil {
			return nil, err
		}
		data, err := s.module.Load(alias, names, scope)
		if err != nil {
			return nil, err
		}
		limited := int64(-1)
		for _, name := range names {
			cols := p.Reads[admit.Object{DB: alias, Name: name}]
			why := evidence.Reason(data, name, cols, scope)
			if name == "calls" && why != "" {
				s.unresolved += evidence.Unresolved(data, scope)
			}
			// The relations of one alias share a load and its omissions.
			if why != "" && limited < 0 {
				limited = evidence.LimitedFiles(data, scope)
				s.limited += limited
			}
			if why != "" && limited > 0 && !relation.PrefixLocal(name) {
				s.unscoped = true
			}
			inputs := data.ID
			if data.ContentDigest != "" && !s.store.policy.ReadOnly {
				inputs, err = s.module.EvidenceDigest(alias, name, cols)
				if err != nil {
					return nil, err
				}
			}
			body, err := json.Marshal([]any{sha256.Sum256([]byte(p.SQL)), inputs, scope, slices.Sorted(maps.Keys(cols))})
			if err != nil {
				return nil, err
			}
			digest := fmt.Sprintf("%x", sha256.Sum256(body))
			src := Source{lease.RootID, data.ID, name, why, digest}
			deps.add(src)
			if alias == "main" && s.store.tracing != nil {
				s.store.tracing.graph[name] = src
			}
		}
	}
	if err := s.store.authorize(ctx, deps); err != nil {
		return nil, err
	}
	return deps, nil
}

func (s *workspaceStore) userObjects(ctx context.Context, db string) (result map[string]string, err error) {
	// #nosec G202 -- Only quoted main or temp identifiers vary. Values use placeholders.
	rows, err := s.c.QueryContext(ctx, "SELECT name,type FROM "+quote(db)+".sqlite_schema WHERE sql IS NOT NULL")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	objects := map[string]string{}
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return nil, err
		}
		if !s.policy.Reserved(name) {
			objects[name] = kind
		} else if db == "temp" && name != "howl_objects" && name != "howl_metadata" && name != "sqlite_sequence" {
			return nil, errors.New("reserved TEMP declaration")
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(objects) > 256 {
		return nil, errors.New("workspace object quota exceeded")
	}
	return objects, nil
}

// Reconcile DDL by actual post-statement names. SQLite rolls the private
// metadata back with the user statement at every savepoint boundary.
func (s *workspaceStore) record(ctx context.Context, p *admit.Plan, deps proof) error {
	for _, db := range []string{"main", "temp"} {
		written := map[string]bool{}
		for o := range p.Writes {
			if o.DB == db && !s.policy.Reserved(o.Name) {
				written[o.Name] = true
			}
		}
		if len(written) == 0 {
			continue
		}
		objects, err := s.userObjects(ctx, db)
		if err != nil {
			return err
		}
		if p.DDL {
			if db == "main" && s.isStaged() {
				if err := s.recordDroppedTables(ctx); err != nil {
					return err
				}
			}
			// #nosec G202 -- Only quoted main or temp identifiers vary. Values use placeholders.
			_, err := s.c.ExecContext(ctx, "DELETE FROM "+quote(db)+".howl_objects WHERE name NOT IN (SELECT name FROM "+quote(db)+".sqlite_schema)")
			if err != nil {
				return err
			}
		}
		for name, kind := range objects {
			if !written[schema.Fold(name)] {
				if !p.DDL {
					continue
				}
				var known bool
				if err := s.c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+quote(db)+".howl_objects WHERE name=?)", name).Scan(&known); err != nil {
					return err
				}
				if known {
					continue
				}
			}
			if kind == "view" {
				view := proof{}
				if err := s.viewEvidence(ctx, db, name, view); err != nil {
					return err
				}
				for _, src := range view {
					deps.add(Source{Root: src.Root, Relation: "workspace"})
				}
				if db == "main" {
					s.tx.deps.merge(deps)
				}
			}
			data, err := json.Marshal(deps.ordered())
			if err != nil {
				return err
			}
			// #nosec G202 -- Only quoted main or temp identifiers vary. Values use placeholders.
			_, err = s.c.ExecContext(ctx, "INSERT OR REPLACE INTO "+quote(db)+".howl_objects VALUES(?,?,?,?)", name, kind, s.generations["main"]+1, string(data))
			if err != nil {
				return err
			}
		}
	}
	return nil
}

type viewTrace struct {
	views map[string]map[string]bool
	graph map[string]Source
}

// Retain only live graph evidence belonging to the view. Reauthorize the
// historical dependencies separately whenever its catalog row is read.
func (s *workspaceStore) retainViews() {
	if s.tracing == nil {
		return
	}
	for name, relations := range s.tracing.views {
		live := proof{}
		for rel := range relations {
			if src, ok := s.tracing.graph[rel]; ok {
				live.add(src)
			}
		}
		if s.evaluated == nil {
			s.evaluated = map[string]proof{}
		}
		s.evaluated[name] = live
	}
}
