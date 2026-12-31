package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
)

// sqlRegionFiles lists the schema, then every other SQL source under
// lycaon/internal. Migration step sources are frozen and are left out.
func sqlRegionFiles(absRoot string) ([]string, error) {
	internal := filepath.Join(absRoot, "lycaon", "internal")
	schema := filepath.Join(internal, "db", "schema.sql")
	migrations := filepath.Join(internal, "db", "migrations")
	paths := []string{schema}
	err := filepath.WalkDir(internal, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case entry.IsDir() && path == migrations:
			return filepath.SkipDir
		case !entry.IsDir() && filepath.Ext(path) == ".sql" && path != schema:
			paths = append(paths, path)
		}
		return nil
	})
	return paths, err
}

var (
	sqlRegionStart = regexp.MustCompile(`^([ \t]*)-- codegen:([A-Za-z0-9]+)(?:([.#@=])([A-Za-z0-9_]+))?:start[ \t]*$`)
	sqlRegionEnd   = regexp.MustCompile(`^[ \t]*-- codegen:([A-Za-z0-9]+(?:[.#@=][A-Za-z0-9_]+)?):end[ \t]*$`)
)

// renderSQLRegions rewrites every region between
//
//	-- codegen:<Enum>[.<group>|#<rank>|=<value>]:start
//	-- codegen:<Enum>[.<group>|#<rank>|=<value>]:end
//
// to one line. A list region holds the enum's values, or one group's, as
// quoted SQL literals in vocab order; the surrounding SQL supplies the column
// and the IN or NOT IN. A value region holds one value the enum declares,
// for a comparison with a single value. A rank region holds one WHEN arm per value for the
// surrounding CASE. A predicate region, <Predicate>[@<alias>], holds the
// predicate's expression over that row alias. It returns the number of
// regions rendered.
func renderSQLRegions(enums map[string]EnumDef, predicates map[string]PredicateDef, source []byte) ([]byte, int, error) {
	lines := bytes.SplitAfter(source, []byte("\n"))
	var out bytes.Buffer
	regions := 0
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		text := strings.TrimRight(string(line), "\r\n")
		if m := sqlRegionEnd.FindStringSubmatch(text); m != nil {
			return nil, 0, fmt.Errorf("line %d: codegen region %s ends without a start", i+1, m[1])
		}
		m := sqlRegionStart.FindStringSubmatch(text)
		if m == nil {
			out.Write(line)
			continue
		}
		indent, name, kind, member := m[1], m[2], m[3], m[4]
		ref := name + kind + member
		var body string
		if predicate, ok := predicates[name]; ok && (kind == "" || kind == "@") {
			body = predicate.sqlExpression(member)
		} else {
			enum, ok := enums[name]
			if !ok || kind == "@" {
				return nil, 0, fmt.Errorf("line %d: codegen region names unknown vocabulary or predicate %s", i+1, ref)
			}
			rendered, err := enum.sqlRegionBody(kind, member)
			if err != nil {
				return nil, 0, fmt.Errorf("line %d: %w", i+1, err)
			}
			body = rendered
		}
		end := -1
		for j := i + 1; j < len(lines); j++ {
			inner := strings.TrimRight(string(lines[j]), "\r\n")
			if sqlRegionStart.MatchString(inner) {
				return nil, 0, fmt.Errorf("line %d: codegen region %s opens inside %s", j+1, inner, ref)
			}
			if em := sqlRegionEnd.FindStringSubmatch(inner); em != nil {
				if em[1] != ref {
					return nil, 0, fmt.Errorf("line %d: codegen region %s ends as %s", j+1, ref, em[1])
				}
				end = j
				break
			}
		}
		if end < 0 {
			return nil, 0, fmt.Errorf("line %d: codegen region %s has no end", i+1, ref)
		}
		eol := "\n"
		if bytes.HasSuffix(line, []byte("\r\n")) {
			eol = "\r\n"
		}
		out.Write(line)
		out.WriteString(indent + body + eol)
		out.Write(lines[end])
		i = end
		regions++
	}
	return out.Bytes(), regions, nil
}

// sqlRegionBody renders one region's line: a list of values, or the WHEN arms
// of a rank.
func (e EnumDef) sqlRegionBody(kind, member string) (string, error) {
	if kind == "=" {
		for _, value := range e.currentValues() {
			if value.ID == member {
				return sqlLiteral(value.ID), nil
			}
		}
		return "", fmt.Errorf("%s declares no current value %q", e.Name, member)
	}
	if kind == "#" {
		if _, ok := e.Ranks[member]; !ok {
			return "", fmt.Errorf("%s declares no rank %q", e.Name, member)
		}
		arms := make([]string, len(e.Values))
		for k, value := range e.Values {
			arms[k] = fmt.Sprintf("WHEN %s THEN %d", sqlLiteral(value.ID), value.Rank[member])
		}
		return strings.Join(arms, " "), nil
	}
	values, err := e.groupValues(member)
	if err != nil {
		return "", err
	}
	literals := make([]string, len(values))
	for k, value := range values {
		literals[k] = sqlLiteral(value.ID)
	}
	return strings.Join(literals, ", "), nil
}

func sqlLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
