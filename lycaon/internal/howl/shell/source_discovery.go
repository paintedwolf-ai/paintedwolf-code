package shell

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/evidence"
	"github.com/lycaon/lycaon/internal/howl/internal/graphsql"
	"github.com/lycaon/lycaon/internal/howl/internal/recordsql"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// sourceDiscovery finds what a planned statement's answer rests on, before the
// statement runs.
type sourceDiscovery struct {
	store    *workspaceStore
	module   *graphsql.Module
	records  *recordsql.Module
	bindings map[string]any
}

// omissions is what a statement's reads left out.
type omissions struct {
	// unresolved counts call sites in scope that are listed in
	// unresolved_calls instead of calls.
	unresolved int64
	// limited counts files left out at the resource limit; unscoped marks such
	// a read of a relation a path prefix does not narrow.
	limited  int64
	unscoped bool
}

func (d sourceDiscovery) find(ctx context.Context, p *admit.Plan) (proof, omissions, error) {
	deps := proof{}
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
		d.store.tracing = &viewTrace{views: map[string]map[string]bool{}, graph: map[string]Source{}}
	}
	for o := range reads {
		if !metadataOnly && (o.DB == schema.CatalogSchema || o.DB == "") && d.store.policy.Objects[schema.CatalogSchema+"."+o.Name].Kind == schema.Catalog {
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
		loads, err := d.object(ctx, o, metadataOnly, deps)
		if err != nil {
			return nil, omissions{}, err
		}
		if loads {
			demands[o.DB] = append(demands[o.DB], o.Name)
		}
	}
	if schema.IntentRequiresSnapshot(p.Intent) && !slices.Contains(demands["main"], "snapshot") {
		demands["main"] = append(demands["main"], "snapshot")
	}
	if catalog || capabilities || plans {
		d.store.tracing = nil
	}
	if err := d.store.refreshEdits(ctx, capabilities, plans); err != nil {
		return nil, omissions{}, err
	}
	if catalog {
		if err := d.store.refresh(ctx, deps); err != nil {
			return nil, omissions{}, err
		}
	}
	if err := d.store.authorize(ctx, deps); err != nil {
		return nil, omissions{}, err
	}
	left, err := d.graph(ctx, p, demands, deps)
	if err != nil {
		return nil, omissions{}, err
	}
	if err := d.store.authorize(ctx, deps); err != nil {
		return nil, omissions{}, err
	}
	return deps, left, nil
}

// object adds what one named relation rests on. loads means that the answer
// comes from the source graph, which has to be loaded to know.
func (d sourceDiscovery) object(ctx context.Context, o admit.Object, metadataOnly bool, deps proof) (loads bool, err error) {
	if o.Name == "coverage" {
		aliases, err := d.recordCoverage(o.DB)
		if err != nil || len(aliases) > 0 {
			return false, errors.Join(err, d.coverage(aliases, deps))
		}
	}
	switch d.store.policy.Object(o.DB, o.Name).Kind {
	case schema.Record:
		d.record(o, deps)
		return false, nil
	case schema.Graph:
		if !metadataOnly {
			return true, nil
		}
		for alias, l := range d.store.leases {
			if o.DB == "" || o.DB == alias {
				deps.add(Source{Root: l.RootID, Relation: "workspace"})
			}
		}
		return false, nil
	case schema.View, schema.Index, schema.Catalog, schema.Intent:
	}
	for db := range d.store.policy.Schemas {
		if db == schema.CatalogSchema || o.DB != "" && o.DB != db {
			continue
		}
		src, err := d.store.objects(ctx, db, o.Name)
		if err != nil {
			return false, err
		}
		deps.merge(src)
	}
	return false, nil
}

// recordCoverage returns the schemas whose record coverage a read of coverage
// means, or none when it means the source graph's.
func (d sourceDiscovery) recordCoverage(db string) ([]string, error) {
	if db != "" {
		if !d.store.policy.Schemas[db] {
			return nil, fail(UnknownObject, "unknown schema")
		}
		if d.records.HasBoundTable(db, "coverage") {
			return []string{db}, nil
		}
		return nil, nil
	}
	if d.records.HasBoundTable("main", "coverage") {
		return []string{"main"}, nil
	}
	if d.store.policy.Object("", "coverage").Kind == schema.Graph {
		return nil, nil
	}
	return d.records.BoundTableAliases("coverage"), nil
}

func (d sourceDiscovery) coverage(aliases []string, deps proof) error {
	for _, alias := range aliases {
		l, ok := d.store.leases[alias]
		if !ok || l.RootID == "" {
			return fail(UnknownObject, "unresolved coverage authority")
		}
		deps.add(Source{Root: l.RootID, Snapshot: d.records.ReadSnapshot(alias), Relation: "coverage"})
	}
	if len(aliases) == 0 {
		return nil
	}
	return deps.addCoverage(d.records.SessionCoverage())
}

// record adds a record relation. Its cursor reads it; planning reads nothing.
// Persistable relations read from the records entry belong to the destination
// root, so any reader of that root can read their lineage.
func (d sourceDiscovery) record(o admit.Object, deps proof) {
	rel, known := recordrelations.Lookup(o.Name)
	main := d.store.leases["main"]
	for alias, l := range d.store.leases {
		if o.DB != "" && o.DB != alias {
			continue
		}
		rootID := l.RootID
		if l.Records && known && rel.Persistable && main != nil && !main.Records {
			rootID = main.RootID
		}
		deps.add(Source{Root: rootID, Snapshot: d.records.ReadSnapshot(alias), Relation: o.Name})
	}
}

// graph loads the demanded source relations of each schema and adds what the
// statement read of them.
func (d sourceDiscovery) graph(ctx context.Context, p *admit.Plan, demands map[string][]string, deps proof) (omissions, error) {
	var left omissions
	scope := evidence.Recognize(p, d.bindings)
	for alias, names := range demands {
		lease := d.store.leases[alias]
		if err := validLease(ctx, lease); err != nil {
			return left, err
		}
		data, err := d.module.Load(alias, names, scope)
		if err != nil {
			return left, err
		}
		limited := int64(-1)
		for _, name := range names {
			cols := p.Reads[admit.Object{DB: alias, Name: name}]
			why := evidence.Reason(data, name, cols, scope)
			if name == "calls" && why != "" {
				left.unresolved += evidence.Unresolved(data, scope)
			}
			// The relations of one alias share a load and its omissions.
			if why != "" && limited < 0 {
				limited = evidence.LimitedFiles(data, scope)
				left.limited += limited
			}
			if why != "" && limited > 0 && !relation.PrefixLocal(name) {
				left.unscoped = true
			}
			inputs := data.ID
			if data.ContentDigest != "" && !d.store.policy.ReadOnly {
				inputs, err = d.module.EvidenceDigest(alias, name, cols)
				if err != nil {
					return left, err
				}
			}
			body, err := json.Marshal([]any{sha256.Sum256([]byte(p.SQL)), inputs, scope, slices.Sorted(maps.Keys(cols))})
			if err != nil {
				return left, err
			}
			src := Source{lease.RootID, data.ID, name, why, fmt.Sprintf("%x", sha256.Sum256(body))}
			deps.add(src)
			if alias == "main" && d.store.tracing != nil {
				d.store.tracing.graph[name] = src
			}
		}
	}
	return left, nil
}
