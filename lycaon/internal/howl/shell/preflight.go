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
		reach := records.Reach(strings.ToLower(obj.DB))
		if reach == nil {
			continue
		}
		meta, ok := recordrelations.Lookup(obj.Name)
		if !ok || !reach.NeedsApproval(meta.Kind) {
			continue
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
		g.kinds = append(g.kinds, meta.Kind)
		g.rels = append(g.rels, meta.Name)
	}
}

// check asks before any backing reader runs.
func (d *askDemand) check(ctx context.Context) error {
	for _, reach := range d.order {
		if err := reach.CheckAskScope(ctx, d.groups[reach].kinds, d.groups[reach].rels); err != nil {
			return err
		}
	}
	return nil
}

var errPreflightStop = errors.New("preflight stop")

// preflight plans an invocation's statements without running them.
type preflight struct {
	s       *session
	ask     askDemand
	planned int
}

// preflightAsk asks once, before the first statement runs, for every approval
// the reachable statements are known to need. It shares execution's statement
// limit, lease check, meter and side-effect-free validation, so a statement
// that would be unreachable or refused never prompts.
func preflightAsk(ctx context.Context, s *session, scripts []string) error {
	if !s.records.HasAnyAsk() {
		return nil
	}
	f := &preflight{s: s}
	for _, script := range scripts {
		err := s.scanScript(ctx, strings.NewReader(script),
			func(line string) error { return f.dot(ctx, line) },
			func(text string, toks []string) error { return f.sql(ctx, text, toks) })
		if err == nil {
			continue
		}
		if !errors.Is(err, errPreflightStop) && (ctx.Err() != nil || Kind(err) == BudgetExceeded || Kind(err) == Stale) {
			return err
		}
		break
	}
	return f.ask.check(ctx)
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
	err = sqlconn.MeterWithClock(ctx, f.s.store.c, sqlconn.StatementDeadline, f.s.deadlineAfter, func(ctx context.Context) (err error) {
		p, err = f.s.compile(ctx, text, toks)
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
