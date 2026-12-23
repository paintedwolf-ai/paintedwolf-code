package shell

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"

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
		deps, err := s.objects(ctx, "main", name)
		if err != nil {
			if kind == "view" {
				continue
			}
			return err
		}
		live, evaluated := s.evaluated[schema.Fold(name)]
		if kind == "view" && evaluated {
			deps.merge(live)
		}
		sources := deps.ordered()
		if err := s.authorize(ctx, deps); err != nil {
			continue
		}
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

// dotArguments splits a dot command as the sqlite3 shell does: single quotes
// are literal and double quotes take C escapes.
func dotArguments(line string) ([]string, error) {
	var out []string
	for {
		line = strings.TrimLeft(line, " \t\r\n")
		if line == "" {
			return out, nil
		}
		quote := line[0]
		if quote != '\'' && quote != '"' {
			end := strings.IndexAny(line, " \t\r\n")
			if end < 0 {
				end = len(line)
			}
			out, line = append(out, line[:end]), line[end:]
			continue
		}
		end := 1
		for end < len(line) && line[end] != quote {
			if quote == '"' && line[end] == '\\' {
				end++
			}
			end++
		}
		if end >= len(line) {
			return nil, fail(Syntax, "unterminated quote in dot command")
		}
		word := line[1:end]
		if quote == '"' {
			word = unescape(word)
		}
		out, line = append(out, word), line[end+1:]
	}
}

// unescape resolves the escapes the sqlite3 shell knows. Any other escaped
// character stands for itself.
func unescape(word string) string {
	known := map[byte]byte{'a': '\a', 'b': '\b', 't': '\t', 'n': '\n', 'v': '\v', 'f': '\f', 'r': '\r'}
	var out []byte
	for i := 0; i < len(word); i++ {
		if word[i] != '\\' || i+1 == len(word) {
			out = append(out, word[i])
			continue
		}
		i++
		if c, ok := known[word[i]]; ok {
			out = append(out, c)
			continue
		}
		value, digits := 0, 0
		for digits < 3 && i+digits < len(word) && word[i+digits] >= '0' && word[i+digits] <= '7' {
			value = value*8 + int(word[i+digits]-'0')
			digits++
		}
		if digits == 0 {
			out = append(out, word[i])
			continue
		}
		out = append(out, byte(value))
		i += digits - 1
	}
	return string(out)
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
	fields, err := dotArguments(line)
	if err != nil {
		return dotAction{}, false, err
	}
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
		return dotAction{cmd: cmd, nullValue: fields[1]}, true, nil
	case ".separator":
		return dotAction{cmd: cmd, separator: fields[1]}, true, nil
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
	sign := ""
	if len(toks) == 6 && (toks[4] == "-" || toks[4] == "+") {
		sign, toks = toks[4], append(toks[:4:4], toks[5])
	}
	if len(toks) != 5 || toks[2] != "set" || !strings.ContainsAny(toks[3][:1], ":@$") {
		return dotAction{cmd: ".parameter"}, errors.New("expected a named literal parameter")
	}
	value := toks[4]
	var literal any
	switch {
	case sign != "" || value[0] == '.' || value[0] >= '0' && value[0] <= '9':
		if n, err := strconv.ParseInt(sign+value, 10, 64); err == nil {
			literal = n
		} else if n, err := strconv.ParseFloat(sign+value, 64); err == nil && value[0] <= '9' {
			literal = n
		} else {
			return dotAction{cmd: ".parameter"}, errors.New("expected a literal, expressions disabled")
		}
	case len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'':
		literal = strings.ReplaceAll(value[1:len(value)-1], "''", "'")
	case len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"':
		literal = strings.ReplaceAll(value[1:len(value)-1], "\"\"", "\"")
	case strings.EqualFold(value, "NULL"):
		literal = nil
	default:
		return dotAction{cmd: ".parameter"}, errors.New("expected a literal, expressions disabled")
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
				if allowed, _ := s.store.policy.Reach.CanReadObject(schema.Fold(table), !s.store.policy.Sourceless[db]); !allowed {
					continue
				}
			}
			deps, err := s.store.objects(ctx, db, table)
			if err != nil {
				if kind == "view" {
					continue
				}
				return err
			}
			if err := s.store.authorize(ctx, deps); err != nil {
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
