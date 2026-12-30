package shell

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// CopyState returns the invocation copy state attached to this connection.
func (r *Reader) CopyState() *CopyState {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil {
		return nil
	}
	return r.s.copyState
}

// Untrusted reports whether any cursor on this connection (or its shared
// CopyState) fetched an untrusted row with an untrusted column in its read set.
func (r *Reader) Untrusted() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil {
		return false
	}
	return r.s.result.Untrusted || r.s.copyState.Untrusted()
}

// Bounds reads how far a numbered record relation reaches, under the authority
// that the rows of the schema's database are read with.
func (r *Reader) Bounds(schema string, relation recordrelations.Name) (recordrelations.Bounds, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil || r.active != nil {
		return recordrelations.Bounds{}, fail(Admission, "reader unavailable")
	}
	lease := r.s.store.leases[schema]
	if lease == nil {
		return recordrelations.Bounds{}, fail(Admission, "database not attached")
	}
	if err := lease.Validate(r.ctx); err != nil {
		return recordrelations.Bounds{}, err
	}
	bounds, err := r.s.records.Bounds(r.ctx, schema, relation)
	if err != nil {
		return recordrelations.Bounds{}, err
	}
	return bounds, lease.Validate(r.ctx)
}

type Prepared struct {
	owner *Reader
	text  string
	toks  []string
	plan  *admit.Plan
	index int
}

// Prepare compiles a single SQL statement on this connection without stepping
// it. Copy-state checks run when Execute is called.
func (r *Reader) Prepare(text string) (*Prepared, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil || r.active != nil {
		return nil, fail(Admission, "reader unavailable")
	}
	text, toks, err := r.statementText(text)
	if err != nil {
		return nil, err
	}
	switch admit.Fold(toks[0]) {
	case "attach", "detach":
		return nil, fail(Unsupported, "unsupported reader operation")
	}
	p := &Prepared{owner: r, text: text, toks: toks, index: r.s.statements}
	err = sqlconn.Meter(r.ctx, r.s.store.c, func(ctx context.Context) error {
		plan, err := r.s.store.policy.Compile(ctx, r.s.store.c, text, toks)
		if err != nil {
			return prepareError(toks, err)
		}
		p.plan = plan
		return nil
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

// Execute uses the plan only while its attachments and reader are unchanged.
func (p *Prepared) Execute(params Parameters) (*Cursor, error) {
	r := p.owner
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil || r.active != nil || r.s.statements != p.index {
		return nil, fail(Admission, "reader changed after prepare")
	}
	return r.execute(p.text, p.toks, p.plan, params)
}

// PlanRead is one schema/relation/column read recorded by SQLite's authorizer.
type PlanRead struct {
	Schema   string
	Relation string
	Column   string
}

// PlanFacts summarizes the read-only authorizer facts collected when preparing
// a statement on a managed Reader connection.
type PlanFacts struct {
	Reads       []PlanRead
	Schemas     []string
	TempObjects []string
	// Functions are the SQL functions the statement calls.
	Functions []string
	// Unserved are the record relations read that no owner serves here.
	Unserved []string
	// Saved are the user's own tables and views read, also through a view.
	Saved  []SavedObject
	Writes bool
	DDL    bool
}

// Facts returns the authorizer read/write/DDL facts collected during Prepare.
func (p *Prepared) Facts() (PlanFacts, error) {
	if p == nil || p.plan == nil {
		return PlanFacts{}, nil
	}
	p.owner.mu.Lock()
	defer p.owner.mu.Unlock()
	if p.owner.s == nil || p.owner.active != nil {
		return PlanFacts{}, fail(Admission, "reader unavailable")
	}
	out := PlanFacts{Functions: p.plan.Functions()}
	out.Writes = len(p.plan.Writes) > 0
	out.DDL = p.plan.DDL
	seenSchema := map[string]bool{}
	for obj, cols := range p.plan.Reads {
		sc := strings.ToLower(strings.TrimSpace(obj.DB))
		if sc == "" {
			sc = "main"
		}
		rel := strings.ToLower(strings.TrimSpace(obj.Name))
		if sc == "temp" {
			out.TempObjects = append(out.TempObjects, rel)
			continue
		}
		saved, found, err := p.owner.s.store.savedRead(p.owner.ctx, obj)
		if err != nil {
			return PlanFacts{}, err
		}
		if found {
			sc = saved.Schema
			if !slices.ContainsFunc(out.Saved, func(o SavedObject) bool { return o.Schema == saved.Schema && o.Name == saved.Name }) {
				out.Saved = append(out.Saved, saved)
			}
		} else if obj.DB == "" && p.owner.s.store.policy.Object("", obj.Name).Kind == 0 {
			// SQLite names no schema for a common table expression.
			continue
		}
		if !seenSchema[sc] {
			seenSchema[sc] = true
			out.Schemas = append(out.Schemas, sc)
		}
		if p.owner.s.records.Unserved(sc, rel) {
			out.Unserved = append(out.Unserved, rel)
		}
		if len(cols) == 0 {
			out.Reads = append(out.Reads, PlanRead{Schema: sc, Relation: rel})
			continue
		}
		for col := range cols {
			out.Reads = append(out.Reads, PlanRead{
				Schema:   sc,
				Relation: rel,
				Column:   strings.ToLower(strings.TrimSpace(col)),
			})
		}
	}
	slices.Sort(out.Schemas)
	slices.Sort(out.TempObjects)
	slices.Sort(out.Unserved)
	slices.SortFunc(out.Saved, func(a, b SavedObject) int { return strings.Compare(a.Schema+"."+a.Name, b.Schema+"."+b.Name) })
	return out, nil
}

// IncompleteEvidence reports whether any executed statement on this Reader
// observed incomplete semantic evidence.
func (r *Reader) IncompleteEvidence() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil {
		return false
	}
	return r.s.result.IncompleteEvidence
}
