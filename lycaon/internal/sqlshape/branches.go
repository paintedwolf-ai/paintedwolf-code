package sqlshape

import (
	"slices"
	"strconv"
	"strings"
)

// Compound is a statement whose top level joins SELECTs with UNION or UNION ALL.
type Compound struct {
	before   compoundPart // a WITH clause
	branches []compoundPart
	joins    []string
	after    compoundPart // ORDER BY and LIMIT
}

// compoundPart is a piece of the statement: its text around each placeholder, and
// the numbers of these.
type compoundPart struct {
	texts  []string
	params []int
}

// SplitCompound splits a statement at its top-level UNIONs. It reports false for
// one SELECT, and for INTERSECT and EXCEPT, which need all of their branches.
func SplitCompound(sql string) (Compound, bool) {
	tokens, err := Lex(sql)
	if err != nil {
		return Compound{}, false
	}
	top := topLevelTokens(tokens)
	keyword := func(tok Token, words ...string) bool {
		return tok.Kind == TokIdent && slices.Contains(words, tok.Upper)
	}
	if slices.ContainsFunc(top, func(tok Token) bool { return keyword(tok, "INTERSECT", "EXCEPT") }) {
		return Compound{}, false
	}
	first := slices.IndexFunc(top, func(tok Token) bool { return keyword(tok, "SELECT") })
	if first < 0 {
		return Compound{}, false
	}
	part := func(from, to int) compoundPart {
		var out compoundPart
		for _, tok := range tokens {
			if tok.Kind == TokParam && tok.Pos >= from && tok.Pos < to {
				out.texts, out.params = append(out.texts, sql[from:tok.Pos]), append(out.params, tok.Param)
				from = tok.End
			}
		}
		out.texts = append(out.texts, sql[from:to])
		return out
	}
	start, end := top[first].Pos, len(sql)
	out := Compound{before: part(0, start), after: part(end, end)}
	for i := first; i < len(top); i++ {
		tok := top[i]
		if tok.Raw == ";" || keyword(tok, "ORDER", "LIMIT") {
			end = tok.Pos
			out.after = part(end, len(sql))
			break
		}
		if !keyword(tok, "UNION") {
			continue
		}
		out.branches = append(out.branches, part(start, tok.Pos))
		join := "UNION"
		start = tok.End
		if i+1 < len(top) && keyword(top[i+1], "ALL") {
			join, start = "UNION ALL", top[i+1].End
		}
		out.joins = append(out.joins, join)
	}
	out.branches = append(out.branches, part(start, end))
	return out, len(out.branches) > 1
}

// Branches returns how many SELECTs the compound joins.
func (c Compound) Branches() int { return len(c.branches) }

// Only writes the statement with these branches alone, and picks their values
// from those of the whole. An empty first row set keeps the result's column names,
// which ORDER BY may use.
func (c Compound) Only(columns []string, params []ParamValue, keep ...int) (string, []ParamValue) {
	var out strings.Builder
	var values []ParamValue
	renumbered := map[int]int{}
	write := func(p compoundPart) {
		for i, number := range p.params {
			if renumbered[number] == 0 {
				values = append(values, params[number-1])
				renumbered[number] = len(values)
			}
			out.WriteString(p.texts[i] + "?" + strconv.Itoa(renumbered[number]))
		}
		out.WriteString(p.texts[len(p.params)])
	}
	write(c.before)
	names := make([]string, len(columns))
	for i, column := range columns {
		names[i] = `NULL AS "` + strings.ReplaceAll(column, `"`, `""`) + `"`
	}
	out.WriteString("SELECT " + strings.Join(names, ", ") + " WHERE 0")
	for _, i := range keep {
		join := "\nUNION ALL "
		// A UNION removes repeated rows from everything before it.
		if slices.Contains(c.joins[max(i-1, 0):], "UNION") {
			join = "\nUNION "
		}
		out.WriteString(join)
		write(c.branches[i])
	}
	out.WriteString("\n")
	write(c.after)
	return out.String(), values
}
