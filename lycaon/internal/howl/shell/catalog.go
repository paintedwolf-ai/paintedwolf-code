package shell

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
)

const (
	clearInvestigations       = "DELETE FROM " + schema.CatalogSchema + ".investigations; DELETE FROM " + schema.CatalogSchema + ".investigation_sources"
	insertInvestigationSource = "INSERT INTO " + schema.CatalogSchema + ".investigation_sources VALUES(?,?,?,?,?,?,?)"
	insertInvestigation       = "INSERT INTO " + schema.CatalogSchema + ".investigations VALUES(?,?,?,?,?,?)"
)

func (s *workspaceStore) refresh(ctx context.Context, visible proof) error {
	if _, err := s.c.ExecContext(ctx, clearInvestigations); err != nil {
		return err
	}
	rows, err := s.c.QueryContext(ctx, "SELECT name,kind,generation FROM main.howl_objects")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name, kind string
		var gen int64
		if err := rows.Scan(&name, &kind, &gen); err != nil {
			return err
		}
		var live proof
		var evaluated bool
		if kind == "view" {
			live, evaluated = s.evaluated[admit.Fold(name)]
		}
		deps, shown, err := s.listed(ctx, "main", kind, name, live)
		if err != nil {
			return err
		}
		if !shown {
			continue
		}
		sources := deps.ordered()
		// Reading status does not inherit the partial status it describes.
		for _, src := range deps {
			visible.add(Source{Root: src.Root, Relation: "workspace"})
		}
		var observed any
		coverage, freshness := "complete", "historical"
		if kind == "view" {
			freshness = "live"
			if !evaluated {
				coverage = "unevaluated"
			}
		}
		for _, src := range sources {
			status := "complete"
			if src.Reason != "" {
				status = "partial"
				if coverage != "unevaluated" {
					coverage = status
				}
			}
			if src.Snapshot != "" {
				observed = src.Snapshot
			}
			if _, err := s.c.ExecContext(ctx, insertInvestigationSource, name, src.Root, src.Snapshot, src.Relation, status, src.Reason, src.Digest); err != nil {
				return err
			}
		}
		if _, err := s.c.ExecContext(ctx, insertInvestigation, name, kind, gen, observed, coverage, freshness); err != nil {
			return err
		}
	}
	return rows.Err()
}

// listed returns the evidence of one object for a listing, with what a live
// view read. An object the caller cannot use is not shown. A failure to find
// that out fails the listing.
func (s *workspaceStore) listed(ctx context.Context, db, kind, name string, live proof) (deps proof, shown bool, err error) {
	deps, err = s.objects(ctx, db, name)
	if err != nil {
		if kind == "view" && omitted(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if len(live) != 0 {
		deps.merge(live)
	}
	if err := s.authorize(ctx, deps); omitted(err) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}
	return deps, true, nil
}

// omitted reports an object the caller cannot use, which a listing leaves
// out. A failure to find that out is never a shorter listing.
func omitted(err error) bool {
	switch Kind(err) {
	case "", Execution, Unreadable, Busy, Recovery, BudgetExceeded, Interrupted:
		return false
	}
	return true
}

type dotAction struct {
	cmd        string
	pattern    string
	mode       string
	nullValue  string
	separator  string
	header     bool
	paramOp    string
	paramName  string
	paramValue any
}

// parseDot validates one dot command line without mutating session state so
// preflight and execution share the exact same admission and stop outcomes.
func (s *session) parseDot(line string) (dotAction, bool, error) {
	if len(line) > sqlconn.MaxSQL {
		return dotAction{}, false, fail(Unsupported, "oversized dot command")
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return dotAction{}, false, nil
	}
	cmd := fields[0]
	switch cmd {
	case ".quit":
		return dotAction{cmd: cmd}, true, errQuit
	case ".parameter":
		act, err := s.parseParameter(line)
		return act, true, err
	case ".tables", ".indexes", ".schema":
		if len(fields) > 2 {
			return dotAction{cmd: cmd}, true, errors.New("unexpected metadata arguments")
		}
		pattern := "%"
		if len(fields) > 1 {
			pattern = fields[1]
		}
		return dotAction{cmd: cmd, pattern: pattern}, true, nil
	}
	if len(fields) != 2 {
		return dotAction{cmd: cmd}, true, errors.New("invalid dot arguments")
	}
	switch cmd {
	case ".mode":
		var probe Options
		if err := probe.setMode(fields[1]); err != nil {
			return dotAction{cmd: cmd}, true, err
		}
		return dotAction{cmd: cmd, mode: fields[1]}, true, nil
	case ".nullvalue":
		return dotAction{cmd: cmd, nullValue: strings.Trim(fields[1], "\"'")}, true, nil
	case ".separator":
		return dotAction{cmd: cmd, separator: strings.Trim(fields[1], "\"'")}, true, nil
	case ".headers":
		switch fields[1] {
		case "on", "1":
			return dotAction{cmd: cmd, header: true}, true, nil
		case "off", "0":
			return dotAction{cmd: cmd, header: false}, true, nil
		default:
			return dotAction{cmd: cmd}, true, errors.New("expected on or off")
		}
	default:
		return dotAction{cmd: cmd}, true, fail(Unsupported, "unsupported managed dot command")
	}
}

func (s *session) parseParameter(line string) (dotAction, error) {
	toks, _, err := sqlconn.Lex(s.store.c, line)
	if err != nil {
		return dotAction{cmd: ".parameter"}, err
	}
	if len(toks) == 3 {
		switch toks[2] {
		case "init", "clear":
			return dotAction{cmd: ".parameter", paramOp: toks[2]}, nil
		}
	}
	if len(toks) != 5 || toks[2] != "set" || !strings.ContainsAny(toks[3][:1], ":@$") {
		return dotAction{cmd: ".parameter"}, errors.New("expected a named literal parameter")
	}
	value := toks[4]
	var literal any
	switch {
	case len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'':
		literal = strings.ReplaceAll(value[1:len(value)-1], "''", "'")
	case len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"':
		literal = strings.ReplaceAll(value[1:len(value)-1], "\"\"", "\"")
	case strings.EqualFold(value, "NULL"):
		literal = nil
	default:
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return dotAction{cmd: ".parameter"}, errors.New("expected a literal, expressions disabled")
		}
		literal = n
	}
	return dotAction{cmd: ".parameter", paramOp: "set", paramName: toks[3], paramValue: literal}, nil
}

func (s *session) dot(ctx context.Context, line string) error {
	act, present, parseErr := s.parseDot(line)
	if !present {
		return parseErr
	}
	s.statements++
	if s.statements > MaxStatements {
		return fail(BudgetExceeded, "statement count exceeded")
	}
	if err := s.store.leases["main"].Validate(ctx); err != nil {
		return err
	}
	if err := s.advancePrefix("dot", line, nil); err != nil {
		return err
	}
	if parseErr != nil {
		return parseErr
	}
	switch act.cmd {
	case ".parameter":
		switch act.paramOp {
		case "clear":
			clear(s.bindings)
		case "set":
			s.bindings[act.paramName] = act.paramValue
		}
		return nil
	case ".tables", ".indexes", ".schema":
		return s.list(ctx, act.cmd, act.pattern)
	case ".mode":
		return s.opts.setMode(act.mode)
	case ".nullvalue":
		s.opts.null = act.nullValue
	case ".separator":
		s.opts.sep = act.separator
	case ".headers":
		s.opts.header = act.header
	}
	return nil
}

func (s *session) list(ctx context.Context, cmd, pattern string) error {
	var lines []string
	combined := proof{}
	scanSchema := func(db string) (err error) {
		// #nosec G202 -- quote escapes schema identifiers. LIKE patterns are bound.
		query := "SELECT type,name,tbl_name,coalesce(sql,'') FROM " + quote(db) + ".sqlite_schema WHERE name LIKE ? OR tbl_name LIKE ? ORDER BY rowid"
		rows, err := s.store.c.QueryContext(ctx, query, pattern, pattern)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, rows.Close()) }()
		for rows.Next() {
			var kind, name, table, ddl string
			if err := rows.Scan(&kind, &name, &table, &ddl); err != nil {
				return err
			}
			if strings.HasPrefix(table, "howl_") || strings.HasPrefix(name, "sqlite_") {
				continue
			}
			if s.store.policy.Reach != nil && db != "temp" && db != schema.CatalogSchema {
				if allowed, _ := s.store.policy.Reach.CanReadObject(admit.Fold(table), !s.store.policy.Sourceless[db]); !allowed {
					continue
				}
			}
			deps, shown, err := s.store.listed(ctx, db, kind, table, nil)
			if err != nil {
				return err
			}
			if !shown {
				continue
			}
			combined.merge(deps)
			if db != "main" && db != "temp" {
				name = db + "." + name
			}
			switch cmd {
			case ".tables":
				if kind == "table" || kind == "view" {
					lines = append(lines, name)
				}
			case ".indexes":
				if kind == "index" {
					lines = append(lines, name)
				}
			case ".schema":
				if o := s.store.policy.Object(db, table); o.Kind == schema.Graph || o.Kind == schema.Record {
					ddl = o.SQL
				}
				if ddl != "" {
					lines = append(lines, ddl+";")
				}
			}
		}
		return rows.Err()
	}
	for db := range s.store.policy.Schemas {
		if err := scanSchema(db); err != nil {
			return err
		}
	}
	if len(lines) == 0 {
		return nil
	}
	if cmd != ".schema" {
		sort.Strings(lines)
	}
	return s.emit(ctx, combined, []byte(strings.Join(lines, "\n")+"\n"), nil)
}
