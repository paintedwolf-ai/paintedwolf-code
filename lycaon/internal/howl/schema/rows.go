package schema

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// The reference uses only positive finite domains. A new form of CHECK
// must extend the validator before it can enter the runtime.
var domainCheck = regexp.MustCompile(`CHECK\(([a-z_]+) IN \((['a-z0-9_, ]+)\)\)`)

func (o *Object) constraints(ctx context.Context, c *sql.Conn) error {
	matches := domainCheck.FindAllStringSubmatch(o.SQL, -1)
	if len(matches) != strings.Count(strings.ToUpper(o.SQL), "CHECK(") {
		return fmt.Errorf("unsupported check on %s", o.Name)
	}
	for _, m := range matches {
		i := o.Position(m[1])
		if i < 0 || o.Columns[i].domain != nil {
			return fmt.Errorf("invalid check column on %s", o.Name)
		}
		allowed := map[any]bool{}
		var values []string
		for _, value := range strings.Split(m[2], ",") {
			value = strings.TrimSpace(value)
			if value[0] == '\'' && value[len(value)-1] == '\'' {
				allowed[value[1:len(value)-1]] = true
				values = append(values, value[1:len(value)-1])
				continue
			}
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return err
			}
			allowed[n] = true
		}
		o.Columns[i].domain, o.Columns[i].Allowed = allowed, values
	}
	rows, err := c.QueryContext(ctx, `SELECT i.name,k.cid FROM pragma_index_list(?) i
 JOIN pragma_index_info(i.name) k WHERE i."unique"=1 ORDER BY i.seq,k.seqno`, o.Name)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var prior string
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err != nil {
			return err
		}
		if n < 0 || n >= len(o.Columns) {
			return fmt.Errorf("unsupported expression index %s", name)
		}
		if name != prior {
			o.unique = append(o.unique, nil)
			prior = name
		}
		i := len(o.unique) - 1
		o.unique[i] = append(o.unique[i], n)
	}
	return rows.Err()
}

// Validate checks rows at the graph boundary. SQLite does not enforce
// declared constraints on virtual table cursor results.
func (obj Object) Validate(ctx context.Context, rows [][]any) error {
	keys := make([]map[string]struct{}, len(obj.unique))
	for i := range keys {
		keys[i] = make(map[string]struct{})
	}
	for i, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(row) != len(obj.Columns) {
			return fmt.Errorf("invalid width in %s row %d", obj.Name, i)
		}
		for j, c := range obj.Columns {
			v := row[j]
			if v == nil && !c.Required {
				continue
			}
			_, text := v.(string)
			_, integer := v.(int64)
			if !(text && c.Type == "TEXT" || integer && c.Type == "INTEGER") {
				return fmt.Errorf("invalid type %s.%s", obj.Name, c.Name)
			}
			if c.domain != nil && !c.domain[v] {
				return fmt.Errorf("invalid domain %s.%s", obj.Name, c.Name)
			}
		}
		for j, indices := range obj.unique {
			key, ok := keyFor(row, indices)
			if !ok {
				continue
			}
			if _, dup := keys[j][key]; dup {
				return fmt.Errorf("duplicate key in %s", obj.Name)
			}
			keys[j][key] = struct{}{}
		}
	}
	return nil
}

// ValidationBytes bounds the key sets Validate allocates for rows.
func (obj Object) ValidationBytes(rows [][]any) int64 {
	var n int64
	for _, indices := range obj.unique {
		for _, row := range rows {
			n += keyEntryBytes
			if len(indices) == 1 {
				if len(row) > indices[0] {
					if _, text := row[indices[0]].(string); !text {
						n += 20
					}
				}
				continue
			}
			var key int64
			for _, i := range indices {
				if i >= len(row) {
					continue
				}
				// Each part is a decimal length, a colon and the value.
				switch v := row[i].(type) {
				case string:
					key += int64(len(v)) + 21
				default:
					key += 41
				}
			}
			// A builder may hold up to twice the key it returns.
			n += 2 * key
		}
	}
	return n
}

// keyEntryBytes covers one Go map entry with a string key and empty value.
const keyEntryBytes = 64

func keyFor(row []any, indices []int) (string, bool) {
	var key strings.Builder
	for _, i := range indices {
		if row[i] == nil {
			return "", false
		} // SQLite considers each NULL distinct.
		part, ok := row[i].(string)
		if !ok {
			part = strconv.FormatInt(row[i].(int64), 10)
		}
		if len(indices) == 1 {
			return part, true
		}
		key.WriteString(strconv.Itoa(len(part)))
		key.WriteByte(':')
		key.WriteString(part)
	}
	return key.String(), true
}
