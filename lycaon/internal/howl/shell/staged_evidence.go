package shell

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/schema"
)

// objectProof is the saved evidence of one workspace object. The staged
// image starts from the committed evidence and every staged statement
// records its own, so publication carries it instead of deriving it again.
type objectProof struct {
	kind    string
	sources []Source
}

func (p objectProof) equal(q objectProof) bool {
	return p.kind == q.kind && slices.Equal(p.sources, q.sources)
}

func readObjectProofs(ctx context.Context, c *sql.Conn, policy admit.Policy) (map[string]objectProof, error) {
	rows, err := c.QueryContext(ctx, "SELECT name,kind,evidence FROM main.howl_objects")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]objectProof{}
	for rows.Next() {
		var name, data string
		var p objectProof
		if err := rows.Scan(&name, &p.kind, &data); err != nil {
			return nil, err
		}
		if policy.Reserved(name) || schema.IsIntentTable(name) {
			continue
		}
		if err := json.Unmarshal([]byte(data), &p.sources); err != nil || len(p.sources) == 0 {
			return nil, fail(Recovery, "invalid workspace evidence")
		}
		if slices.ContainsFunc(p.sources, func(src Source) bool { return src.Root == "" }) {
			return nil, fail(Recovery, "missing source identity")
		}
		out[schema.Fold(name)] = p
	}
	return out, rows.Err()
}

// publishedProofs names the staged objects whose evidence publication must
// write: every created or changed object and any object whose evidence moved.
func (in *stagedInspect) publishedProofs() []string {
	names := map[string]bool{}
	for key, so := range in.stagedObjs {
		name := schema.Fold(so.Name)
		do, saved := in.destObjs[key]
		if !saved || do.SQL != so.SQL || in.changedTables[name] || !in.stagedProofs[name].equal(in.destProofs[name]) {
			names[name] = true
		}
	}
	return slices.Sorted(maps.Keys(names))
}

// evidence is everything this change set depends on, including what the
// removed objects carried.
func (in *stagedInspect) evidence(root string) (proof, error) {
	deps := proof{}
	deps.add(Source{Root: root, Relation: "workspace"})
	for _, name := range in.publishedProofs() {
		p, recorded := in.stagedProofs[name]
		if !recorded {
			return nil, fail(Recovery, "missing staged evidence")
		}
		for _, src := range p.sources {
			deps.add(src)
		}
	}
	for key, do := range in.destObjs {
		if _, kept := in.stagedObjs[key]; kept {
			continue
		}
		for _, src := range in.destProofs[schema.Fold(do.Name)].sources {
			deps.add(src)
		}
	}
	return deps, nil
}

// publishEvidence writes each object's staged evidence with the published
// rows. Reads of a published object keep every root it was derived from.
func (p *stagedPublisher) publishEvidence(ctx context.Context) error {
	c, in := p.s.store.c, p.in
	if _, err := c.ExecContext(ctx, "DELETE FROM main.howl_objects WHERE name NOT IN (SELECT name FROM main.sqlite_schema)"); err != nil {
		return err
	}
	names := map[string]schemaObject{}
	for _, so := range in.stagedObjs {
		names[schema.Fold(so.Name)] = so
	}
	generation := p.s.store.generations["main"] + 1
	for _, name := range in.publishedProofs() {
		src, recorded := in.stagedProofs[name]
		if !recorded {
			return fail(Recovery, "missing staged evidence")
		}
		data, err := json.Marshal(src.sources)
		if err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, "INSERT OR REPLACE INTO main.howl_objects VALUES(?,?,?,?)", names[name].Name, src.kind, generation, string(data)); err != nil {
			return err
		}
	}
	return nil
}

// verifyImported requires the destination to hold exactly the approved
// objects and rows before the transaction commits.
func (p *stagedPublisher) verifyImported(ctx context.Context) error {
	objs, err := readSchemaObjects(ctx, p.s.store.c, p.s.store.policy)
	if err != nil {
		return err
	}
	if !maps.Equal(objs, p.in.stagedObjs) {
		return fail(Execution, "published schema differs from the staged change set")
	}
	for _, name := range slices.Sorted(maps.Keys(p.in.stagedTables)) {
		if !p.in.changedTables[name] {
			continue
		}
		same, err := tablesEqual(ctx, p.s.store.c, p.in.staged, p.in.stagedTables[name])
		if err != nil {
			return err
		}
		if !same {
			return fail(Execution, "published rows differ from the staged change set")
		}
	}
	return nil
}
