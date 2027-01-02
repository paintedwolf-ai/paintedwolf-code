package shell

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
	kind := Kind(err)
	return kind != "" && kind != Execution && !kind.IsUndecided()
}

func (s *session) dot(ctx context.Context, line string) error {
	if s.holdsSecret(line) {
		s.statements++
		return s.misplacedSecret()
	}
	act, present, parseErr := parseDot(s.store.c, line)
	if !present {
		return parseErr
	}
	s.statements++
	if s.statements > MaxStatements {
		return reached(hardening.BoundStatements, MaxStatements)
	}
	if err := s.store.leases["main"].Validate(ctx); err != nil {
		return err
	}
	if parseErr != nil {
		return parseErr
	}
	s.result.Ran = true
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
		s.result.didOther = true
		return s.list(ctx, act.cmd, act.pattern)
	case ".mode":
		return s.opts.setMode(act.mode)
	case ".nullvalue":
		s.opts.null = act.nullValue
	case ".separator":
		s.opts.sep = act.separator
	case ".headers":
		if act.header {
			s.opts.headers = headersWithRows
		} else {
			s.opts.headers = headersNever
		}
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
			if allowed, _ := s.store.policy.MayRead(db, table); !allowed {
				continue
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
					if o.Kind == schema.Record {
						if rel, ok := recordrelations.Lookup(table); ok && rel.Write != nil {
							ddl = annotateHostColumns(ddl, rel.Write)
						}
					}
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
	return s.emit(ctx, combined, []byte(strings.Join(lines, "\n")+"\n"), rowSources{})
}

// annotateHostColumns marks host-owned columns in a CREATE TABLE statement
// with an SQL comment from the same WriteSpec that refuses writes to them.
func annotateHostColumns(ddl string, write *recordrelations.WriteSpec) string {
	openIdx := strings.IndexByte(ddl, '(')
	closeIdx := strings.LastIndexByte(ddl, ')')
	if openIdx < 0 || closeIdx <= openIdx || write == nil {
		return ddl
	}
	body := ddl[openIdx+1 : closeIdx]
	var out strings.Builder
	out.Grow(len(ddl) + 128)
	out.WriteString(ddl[:openIdx+1])
	start := 0
	depth := 0
	inSingle, inDouble, inComment, inLineComment := false, false, false, false
	flush := func(end int, sep string) {
		part := body[start:end]
		if col := leadingColumnName(part); col != "" && write.IsHostColumn(col) {
			trimmed := strings.TrimRight(part, " \t\r\n")
			out.WriteString(trimmed)
			out.WriteString(" /* set by host */")
			out.WriteString(part[len(trimmed):])
		} else {
			out.WriteString(part)
		}
		out.WriteString(sep)
		start = end + len(sep)
	}
	for i := 0; i < len(body); i++ {
		c := body[i]
		switch {
		case inLineComment:
			if c == '\n' {
				inLineComment = false
			}
		case inComment:
			if c == '*' && i+1 < len(body) && body[i+1] == '/' {
				inComment = false
				i++
			}
		case inSingle:
			if c == '\'' {
				if i+1 < len(body) && body[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
		case inDouble:
			if c == '"' {
				if i+1 < len(body) && body[i+1] == '"' {
					i++
				} else {
					inDouble = false
				}
			}
		case c == '-' && i+1 < len(body) && body[i+1] == '-':
			inLineComment = true
			i++
		case c == '/' && i+1 < len(body) && body[i+1] == '*':
			inComment = true
			i++
		case c == '\'':
			inSingle = true
		case c == '"':
			inDouble = true
		case c == '(':
			depth++
		case c == ')':
			if depth > 0 {
				depth--
			}
		case c == ',' && depth == 0:
			flush(i, ",")
		}
	}
	flush(len(body), "")
	out.WriteString(ddl[closeIdx:])
	return out.String()
}

func leadingColumnName(def string) string {
	s := def
	for {
		s = strings.TrimLeft(s, " \t\r\n")
		if strings.HasPrefix(s, "--") {
			nl := strings.IndexByte(s, '\n')
			if nl < 0 {
				return ""
			}
			s = s[nl+1:]
			continue
		}
		if strings.HasPrefix(s, "/*") {
			end := strings.Index(s[2:], "*/")
			if end < 0 {
				return ""
			}
			s = s[2+end+2:]
			continue
		}
		break
	}
	if s == "" {
		return ""
	}
	if s[0] == '"' {
		end := strings.IndexByte(s[1:], '"')
		if end < 0 {
			return ""
		}
		return s[1 : 1+end]
	}
	i := 0
	for i < len(s) && (s[i] == '_' || (s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= '0' && s[i] <= '9')) {
		i++
	}
	return s[:i]
}
