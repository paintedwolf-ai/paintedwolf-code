package shell

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/recordsql"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// askDemand is the record reads that need a person's approval, grouped by the
// reach that asks for it, so one reach asks once.
type askDemand struct {
	order  []*recordrelations.Reach
	groups map[*recordrelations.Reach]*askGroup
}

type askGroup struct {
	kinds []recordrelations.Kind
	rels  []recordrelations.Name
}

func (d *askDemand) add(records *recordsql.Module, p *admit.Plan) {
	for obj := range p.Reads {
		if rel, ok := boundRecord(records, obj); ok {
			d.read(records, obj.DB, rel)
		}
	}
	// A written reference reads the row it names.
	for obj, cols := range p.RequestWriteCols {
		for col := range cols {
			if ref := records.Reference(obj.DB, obj.Name, col); ref != nil {
				if rel, ok := recordrelations.Lookup(string(ref.Relation)); ok {
					d.read(records, obj.DB, rel)
				}
			}
		}
	}
}

func (d *askDemand) read(records *recordsql.Module, db string, rel recordrelations.Relation) {
	reach := records.Reach(strings.ToLower(db))
	if reach == nil || !reach.NeedsApproval(rel.Kind) {
		return
	}
	g := d.groups[reach]
	if g == nil {
		g = &askGroup{}
		if d.groups == nil {
			d.groups = map[*recordrelations.Reach]*askGroup{}
		}
		d.groups[reach] = g
		d.order = append(d.order, reach)
	}
	g.kinds = append(g.kinds, rel.Kind)
	g.rels = append(g.rels, rel.Name)
}

// request asks for every approval. The caller holds no transaction and spends no
// statement time.
func (d *askDemand) request(ctx context.Context) error {
	for _, reach := range d.order {
		if err := reach.CheckAskScope(ctx, d.groups[reach].kinds, d.groups[reach].rels); err != nil {
			return err
		}
	}
	return nil
}

var errPreflightStop = errors.New("preflight stop")

// preflight plans an invocation's statements without running them, skipping
// the ones that already ran.
type preflight struct {
	s       *session
	ran     int
	ask     askDemand
	planned int
}

// askAhead requests every approval that the statement about to run and the
// ones after it are known to need. A plan ends at an ATTACH and at a statement
// that needs an object the script has yet to create, so the first statement
// past the plan starts another. Inside a transaction nothing is asked, because
// the wait would hold its locks.
//
// Planning shares execution's statement limit, lease check, meter and
// side-effect-free validation, so a statement that would be unreachable or
// refused never prompts.
func (s *session) askAhead(ctx context.Context, text string, toks []string) error {
	if s.statements <= s.askPlanned || !s.records.HasAnyAsk() || !s.store.autocommit() {
		return nil
	}
	f := &preflight{s: s, ran: s.statements - 1}
	if s.scripts == nil {
		f.planned = f.ran
		if err := f.sql(ctx, text, toks); err != nil && !errors.Is(err, errPreflightStop) {
			return err
		}
	} else if err := f.scripts(ctx); err != nil {
		return err
	}
	s.askPlanned = max(f.planned, s.statements)
	return f.ask.request(ctx)
}

// askPlan requests the approvals of one compiled statement.
func (s *session) askPlan(ctx context.Context, p *admit.Plan) error {
	if !s.store.autocommit() {
		return nil
	}
	var ask askDemand
	ask.add(s.records, p)
	return ask.request(ctx)
}

// requireApproval refuses a read that nobody approved, without asking: the
// statement's time is running and a transaction may be open.
func (s *session) requireApproval(p *admit.Plan) error {
	absent := recordrelations.ApprovalRequired
	if !s.store.autocommit() {
		absent = recordrelations.ApprovalInTransaction
	}
	var ask askDemand
	ask.add(s.records, p)
	for _, reach := range ask.order {
		g := ask.groups[reach]
		if err := reach.RequireApproval(g.kinds[0], g.rels[0], absent); err != nil {
			return err
		}
	}
	return nil
}

func (f *preflight) scripts(ctx context.Context) error {
	for _, script := range f.s.scripts {
		err := f.s.scanScript(ctx, strings.NewReader(script),
			func(line string) error { return f.dot(ctx, line) },
			func(text string, toks []string) error { return f.sql(ctx, text, toks) })
		if err == nil {
			continue
		}
		if errors.Is(err, errPreflightStop) {
			// The statement that ended the plan is not part of it.
			f.planned--
			return nil
		}
		if ctx.Err() != nil || Kind(err) == BudgetExceeded || Kind(err) == Stale {
			return err
		}
		return nil
	}
	return nil
}

func (f *preflight) dot(ctx context.Context, line string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, present, parseErr := f.s.parseDot(line)
	if present {
		if err := f.count(ctx); err != nil {
			return err
		}
	}
	if f.planned <= f.ran {
		return nil
	}
	if parseErr != nil {
		return errPreflightStop
	}
	return nil
}

func (f *preflight) sql(ctx context.Context, text string, toks []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(toks) == 0 || len(toks) == 1 && toks[0] == ";" {
		return nil
	}
	if err := f.count(ctx); err != nil {
		return err
	}
	if f.planned <= f.ran {
		return nil
	}
	d, err := f.s.classifyStatement(toks)
	if err != nil {
		return errPreflightStop
	}
	switch d.class {
	case stmtEmpty, stmtMetadata:
		return nil
	case stmtAttach:
		// A valid ATTACH or DETACH changes the attached schemas and cannot be
		// planned without opening them; later statements ask when they run.
		return errPreflightStop
	}
	var p *admit.Plan
	err = sqlconn.MeterWithClock(ctx, f.s.store.c, sqlconn.StatementDeadline, f.s.deadlineAfter, func(context.Context) (err error) {
		p, err = f.s.compile(text, toks)
		return err
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return errPreflightStop
	}
	f.ask.add(f.s.records, p)
	return nil
}

func (f *preflight) count(ctx context.Context) error {
	f.planned++
	if f.planned > MaxStatements {
		return errPreflightStop
	}
	return f.s.store.leases["main"].Validate(ctx)
}
