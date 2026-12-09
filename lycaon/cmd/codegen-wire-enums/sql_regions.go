package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// sqlRegionFiles are the SQL sources whose codegen regions the vocabularies
// fill: the fresh-install schema and the sqlc queries. Migration steps are
// frozen by checksum and keep the literal values they shipped with.
func sqlRegionFiles(absRoot string) ([]string, error) {
	db := filepath.Join(absRoot, "lycaon", "internal", "db")
	queries, err := filepath.Glob(filepath.Join(db, "queries", "*.sql"))
	if err != nil {
		return nil, err
	}
	return append([]string{filepath.Join(db, "schema.sql")}, queries...), nil
}

var (
	sqlRegionStart = regexp.MustCompile(`^([ \t]*)-- codegen:([A-Za-z0-9]+)(?:\.([a-z0-9_]+))?:start[ \t]*$`)
	sqlRegionEnd   = regexp.MustCompile(`^[ \t]*-- codegen:([A-Za-z0-9]+(?:\.[a-z0-9_]+)?):end[ \t]*$`)
)

// renderSQLRegions rewrites every region between
//
//	-- codegen:<Enum>[.<group>]:start
//	-- codegen:<Enum>[.<group>]:end
//
// to one line listing the enum's values, or one group's, as quoted SQL
// literals in vocab order. The surrounding SQL supplies the column and the
// IN or NOT IN. It returns the number of regions rendered.
func renderSQLRegions(enums map[string]EnumDef, source []byte) ([]byte, int, error) {
	lines := bytes.SplitAfter(source, []byte("\n"))
	var out bytes.Buffer
	regions := 0
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		text := strings.TrimRight(string(line), "\n")
		if m := sqlRegionEnd.FindStringSubmatch(text); m != nil {
			return nil, 0, fmt.Errorf("line %d: codegen region %s ends without a start", i+1, m[1])
		}
		m := sqlRegionStart.FindStringSubmatch(text)
		if m == nil {
			out.Write(line)
			continue
		}
		indent, name, group := m[1], m[2], m[3]
		ref := name
		if group != "" {
			ref += "." + group
		}
		enum, ok := enums[name]
		if !ok {
			return nil, 0, fmt.Errorf("line %d: codegen region names unknown vocabulary %s", i+1, name)
		}
		values, err := enum.groupValues(group)
		if err != nil {
			return nil, 0, fmt.Errorf("line %d: %w", i+1, err)
		}
		end := -1
		for j := i + 1; j < len(lines); j++ {
			inner := strings.TrimRight(string(lines[j]), "\n")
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
		literals := make([]string, len(values))
		for k, value := range values {
			literals[k] = "'" + strings.ReplaceAll(value.ID, "'", "''") + "'"
		}
		out.Write(line)
		out.WriteString(indent + strings.Join(literals, ", ") + "\n")
		out.Write(lines[end])
		i = end
		regions++
	}
	return out.Bytes(), regions, nil
}
