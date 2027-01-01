package recordrelations

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// ReleasedCall says where a call of a released tool has the values of the
// statement that stands for it. An argument with the name of a column needs no
// entry.
type ReleasedCall struct {
	// Each names the argument whose elements are one row each.
	Each string `yaml:"each,omitempty"`
	// OrEach names a second argument whose elements are rows of the same form.
	OrEach string `yaml:"or_each,omitempty"`
	// Clear names the argument that takes the place of all rows.
	Clear string `yaml:"clear,omitempty"`
	// Prefix stands before a number in the call's name of a row.
	Prefix string `yaml:"prefix,omitempty"`
	// Set gives columns a value that no argument carries.
	Set map[string]string `yaml:"set,omitempty"`
	// Columns and Where map a column to its argument.
	Columns map[string]string `yaml:"columns,omitempty"`
	Where   map[string]string `yaml:"where,omitempty"`
	// Expressions give a column as SQL, with {argument} for a value of the call.
	Expressions map[string]string `yaml:"expressions,omitempty"`
}

// CallStatement is the SQL that does what a call of a released tool asked for.
type CallStatement struct {
	SQL string
	// Relation is the relation that the first statement names. Database is the
	// command word of its folder's database, and empty for the session records.
	Relation Name
	Database string
	// Reads is a query. Opens is one whose result is the path of a file that
	// holds the answer.
	Reads, Opens bool
	// Unplaced names the call's arguments that the SQL does not carry, sorted.
	Unplaced []string
}

// RelationsForTool names the relations whose rows do a released tool's work.
func RelationsForTool(tool string) []Name {
	var out []Name
	for _, r := range compiled {
		if len(r.ReleasedReads[tool]) > 0 || r.Write != nil && slices.ContainsFunc(r.Write.Operations, func(op WriteOperation) bool {
			return slices.Contains(op.ReleasedTools, tool)
		}) {
			out = append(out, r.Name)
		}
	}
	return out
}

// StatementForCall writes the call as the rows that stand for it, or as the query
// that answers it. It reports false when no row carries any of it. Whether the caller may run the SQL is
// for the caller to ask.
func StatementForCall(tool string, args map[string]any, place ReadPlace) (CallStatement, bool) {
	if read, ok := readForCall(compiled, tool, args, place); ok {
		return read, true
	}
	return statementForCall(compiled, tool, args)
}

func statementForCall(relations []Relation, tool string, args map[string]any) (CallStatement, bool) {
	type carrier struct {
		relation Relation
		op       WriteOperation
	}
	var carriers []carrier
	for _, r := range relations {
		if r.Write == nil {
			continue
		}
		for _, op := range r.Write.Operations {
			if slices.Contains(op.ReleasedTools, tool) {
				carriers = append(carriers, carrier{r, op})
			}
		}
	}
	placed := map[string]bool{}
	var clears, statements []string
	for _, c := range carriers {
		call, declared := c.op.ReleasedCalls[tool]
		if !declared && (len(carriers) > 1 || !c.op.inserts()) {
			continue
		}
		if call.Clear != "" && args[call.Clear] != nil {
			clears = append(clears, fmt.Sprintf("DELETE FROM %s;", c.relation.Name))
		}
		if call.Each == "" {
			used := map[string]bool{}
			if sql, ok := c.op.callStatement(c.relation, call, callValues{row: args, used: used, placed: placed}); ok {
				statements = append(statements, sql)
				maps.Copy(placed, used)
			}
			continue
		}
		for _, argument := range []string{call.Each, call.OrEach} {
			rows := elements(argument, args[argument])
			whole := true
			for _, row := range rows {
				used := map[string]bool{}
				sql, ok := c.op.callStatement(c.relation, call, callValues{row: row, shared: args, used: used, placed: placed})
				if ok {
					statements = append(statements, sql)
				}
				whole = whole && ok && len(used) == len(row)
			}
			if len(rows) > 0 {
				placed[argument] = whole
			}
		}
	}
	if len(statements) == 0 {
		return CallStatement{}, false
	}
	statements = append(clears, statements...)
	out := CallStatement{SQL: strings.Join(statements, "\n"), Relation: carriers[0].relation.Name}
	if len(statements) > 1 {
		out.SQL = "BEGIN;\n" + out.SQL + "\nCOMMIT;"
	}
	out.Unplaced = unplaced(args, placed)
	return out, true
}

// RowStatement writes set into the relation and names the operation: a new row,
// or the change or removal of the row that where names. A new row whose plain
// column has a list becomes one row for each of its elements. It reports false
// when no operation has that form or a value has no column an agent writes.
func RowStatement(name Name, set, where map[string]any) (statement, operation string, ok bool) {
	r, ok := Lookup(string(name))
	if !ok || r.Write == nil {
		return "", "", false
	}
	if len(where) == 0 {
		if column, values := listedColumn(r, set); column != "" {
			return rowsStatement(r, set, column, values)
		}
	}
	row, call := maps.Clone(set), ReleasedCall{Where: map[string]string{}}
	if row == nil {
		row = map[string]any{}
	}
	for column, value := range where {
		if _, both := set[column]; both {
			return "", "", false
		}
		row[column], call.Where[column] = value, column
	}
	for _, op := range r.Write.Operations {
		if op.inserts() != (len(where) == 0) || len(where) > 0 && op.hasForm(WriteFormUpdate) != (len(set) > 0) {
			continue
		}
		used := map[string]bool{}
		if sql, ok := op.callStatement(r, call, callValues{row: row, used: used}); ok && len(used) == len(row) {
			return sql, op.ID, true
		}
	}
	return "", "", false
}

// listedColumn finds the column that set gives a list though it holds one value.
func listedColumn(r Relation, set map[string]any) (string, []any) {
	for _, column := range slices.Sorted(maps.Keys(set)) {
		if r.Write.Columns[column].Shape == ShapeJSON {
			continue
		}
		switch values := set[column].(type) {
		case []any:
			return column, values
		case []string:
			out := make([]any, len(values))
			for i, value := range values {
				out[i] = value
			}
			return column, out
		}
	}
	return "", nil
}

func rowsStatement(r Relation, set map[string]any, column string, values []any) (statement, operation string, ok bool) {
	for _, value := range values {
		row := maps.Clone(set)
		row[column] = value
		one, op, ok := RowStatement(r.Name, row, nil)
		if !ok {
			return "", "", false
		}
		if statement == "" {
			statement, operation = one, op
			continue
		}
		_, tuple, _ := strings.Cut(one, "\nVALUES ")
		statement = strings.TrimSuffix(statement, ";") + ",\n  " + tuple
	}
	return statement, operation, statement != ""
}

// elements are an argument's elements as rows. A bare value is the row's one
// argument, under the name of the whole.
func elements(argument string, value any) []map[string]any {
	list, _ := value.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		row, ok := item.(map[string]any)
		if !ok {
			row = map[string]any{argument: item}
		}
		out = append(out, row)
	}
	return out
}

// callValues are the arguments that one row's statement takes its values from.
type callValues struct {
	// row has the row's own arguments, and shared those of the whole call.
	row, shared map[string]any
	// used and placed mark the arguments of each that the statement took.
	used, placed map[string]bool
}

func (v callValues) take(argument string) any {
	if value := v.row[argument]; value != nil {
		v.used[argument] = true
		return value
	}
	value := v.shared[argument]
	if value != nil {
		v.placed[argument] = true
	}
	return value
}

// callStatement writes one row's statement and marks the arguments it used. It
// reports false when the call leaves the statement without a value or without a
// row to act on. An insert that needs no argument states its columns by Set.
func (op WriteOperation) callStatement(r Relation, call ReleasedCall, args callValues) (string, bool) {
	var columns, values []string
	carried := false
	for _, column := range r.Columns {
		spec := r.Write.Columns[column]
		if spec.Authority != ColumnAgent || call.Where[column] != "" {
			continue
		}
		if fixed, ok := call.Set[column]; ok {
			columns, values = append(columns, column), append(values, SQLText(fixed))
			carried = carried || len(call.Columns) == 0
			continue
		}
		if expression := call.Expressions[column]; expression != "" {
			value, ok := fillExpression(expression, args)
			if !ok {
				return "", false
			}
			columns, values = append(columns, column), append(values, value)
			continue
		}
		argument := column
		if renamed := call.Columns[column]; renamed != "" {
			argument = renamed
		}
		value := args.take(argument)
		if value == nil {
			continue
		}
		carried = true
		columns, values = append(columns, column), append(values, sqlValue(spec.Shape, value))
	}
	if op.inserts() {
		if !carried {
			return "", false
		}
		return fmt.Sprintf("INSERT INTO %s(%s)\nVALUES (%s);", r.Name, strings.Join(columns, ", "), strings.Join(values, ",\n  ")), true
	}
	where := make([]string, 0, len(call.Where))
	for _, column := range slices.Sorted(maps.Keys(call.Where)) {
		value := args.take(call.Where[column])
		if value == nil {
			return "", false
		}
		where = append(where, column+" = "+call.rowName(r.Write.Columns[column].Shape, value))
	}
	if len(where) == 0 {
		return "", false
	}
	condition := strings.Join(where, " AND ")
	if !op.hasForm(WriteFormUpdate) {
		return fmt.Sprintf("DELETE FROM %s\nWHERE %s;", r.Name, condition), len(columns) == 0
	}
	if len(columns) == 0 {
		return "", false
	}
	sets := make([]string, len(columns))
	for i := range columns {
		sets[i] = columns[i] + " = " + values[i]
	}
	return fmt.Sprintf("UPDATE %s SET %s\nWHERE %s;", r.Name, strings.Join(sets, ", "), condition), true
}

// rowName is the value that finds a row, as a number when the call's name for
// the row is one behind the prefix.
func (call ReleasedCall) rowName(shape ColumnShape, value any) string {
	if text, ok := value.(string); ok && call.Prefix != "" {
		if number, err := strconv.ParseUint(strings.TrimPrefix(text, call.Prefix), 10, 63); err == nil {
			return strconv.FormatUint(number, 10)
		}
	}
	return sqlValue(shape, value)
}

var expressionArgument = regexp.MustCompile(`\{([a-z_]+)\}`)

// fillExpression puts the call's arguments into expression as SQL values. It
// reports false when the call lacks one.
func fillExpression(expression string, args callValues) (string, bool) {
	whole := true
	filled := expressionArgument.ReplaceAllStringFunc(expression, func(match string) string {
		value := args.take(match[1 : len(match)-1])
		if value == nil {
			whole = false
			return match
		}
		return sqlValue(ShapeText, value)
	})
	return filled, whole
}

func (op WriteOperation) hasForm(kind WriteFormKind) bool {
	return slices.ContainsFunc(op.Forms, func(f WriteFormSpec) bool { return f.Kind == kind })
}

func sqlValue(shape ColumnShape, value any) string {
	if shape == ShapeJSON {
		if text, ok := value.(string); ok {
			var parsed any
			if json.Unmarshal([]byte(text), &parsed) == nil {
				value = parsed
			}
		}
		return SQLJSON(value)
	}
	switch v := value.(type) {
	case map[string]any, []any:
		return SQLJSON(v)
	case bool:
		if v {
			return "1"
		}
		return "0"
	}
	return sqlScalar(value)
}

// SQLText is text as an SQL string literal.
func SQLText(text string) string { return "'" + strings.ReplaceAll(text, "'", "''") + "'" }

// SQLJSON builds a JSON value with SQL functions, so that no text in it needs
// JSON escapes.
func SQLJSON(value any) string {
	switch v := value.(type) {
	case map[string]any:
		parts := make([]string, 0, 2*len(v))
		for _, key := range slices.Sorted(maps.Keys(v)) {
			parts = append(parts, SQLText(key), SQLJSON(v[key]))
		}
		return "json_object(" + strings.Join(parts, ", ") + ")"
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = SQLJSON(item)
		}
		return "json_array(" + strings.Join(parts, ", ") + ")"
	case bool:
		return "json('" + strconv.FormatBool(v) + "')"
	}
	return sqlScalar(value)
}

func sqlScalar(value any) string {
	switch v := value.(type) {
	case nil:
		return "NULL"
	case string:
		return SQLText(v)
	case json.Number:
		return v.String()
	case float64:
		if v == math.Trunc(v) && math.Abs(v) < 1<<53 {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'g', -1, 64)
	}
	return fmt.Sprint(value)
}

// SQLiteCommand runs sql on database, a shell operand, from a quoted heredoc.
// The heredoc ends with a word that is no line of sql.
func SQLiteCommand(database, sql string) string {
	end, lines := "SQL", strings.Split(sql, "\n")
	for slices.Contains(lines, end) {
		end += "_"
	}
	return "sqlite3 " + database + " <<'" + end + "'\n" + sql + "\n" + end
}

func (op WriteOperation) validateReleasedCalls(w *WriteSpec) error {
	for tool, call := range op.ReleasedCalls {
		if !slices.Contains(op.ReleasedTools, tool) {
			return fmt.Errorf("operation %q describes calls of %q, which is not one of its released_tools", op.ID, tool)
		}
		for column := range call.Where {
			if _, ok := w.Columns[column]; !ok {
				return fmt.Errorf("operation %q finds the row of a %s call by unknown column %q", op.ID, tool, column)
			}
		}
		for _, column := range slices.Concat(slices.Collect(maps.Keys(call.Set)), slices.Collect(maps.Keys(call.Columns)), slices.Collect(maps.Keys(call.Expressions))) {
			if spec, ok := w.Columns[column]; !ok || spec.Authority != ColumnAgent {
				return fmt.Errorf("operation %q writes column %q of a %s call, which no agent writes", op.ID, column, tool)
			}
		}
		if op.inserts() == (len(call.Where) > 0) {
			return fmt.Errorf("operation %q: a %s call names its row by where unless the operation inserts", op.ID, tool)
		}
	}
	return nil
}
