package graphsql

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"modernc.org/sqlite/vtab"
)

var indexedColumns = [...]string{"callee_id", "caller_id", "callee", "path"}

type table struct {
	m   *Module
	key tableKey
	obj interface{ Position(string) int }
}

func (t *table) BestIndex(info *vtab.IndexInfo) error {
	info.EstimatedRows = 50000
	info.EstimatedCost = 50000
	for _, name := range indexedColumns {
		col := t.obj.Position(name)
		if col < 0 {
			continue
		}
		for i, c := range info.Constraints {
			if c.Column != col || !c.Usable || c.Op != vtab.OpEQ || c.Collation != "BINARY" {
				continue
			}
			info.Constraints[i].ArgIndex = 0
			info.IdxNum = int64(col + 1)
			info.EstimatedCost = 32
			info.EstimatedRows = 32
			return nil
		}
	}
	return nil
}
func (t *table) Open() (vtab.Cursor, error) {
	s := t.m.scans[t.key]
	if s == nil || t.m.statement == nil {
		return nil, errors.New("graph read was not prepared")
	}
	s.lease.retain()
	return &cursor{t: t, s: s, lease: s.lease, ctx: t.m.statement}, nil
}
func (t *table) Disconnect() error { return nil }
func (t *table) Destroy() error    { return errors.New("protected graph table") }

type cursor struct {
	t       *table
	s       *scan
	lease   *imageLease
	ctx     context.Context
	subset  []int32
	indexed bool
	offset  int
}

func (c *cursor) Filter(n int, _ string, args []vtab.Value) error {
	ctx := c.ctx
	if err := ctx.Err(); err != nil {
		return err
	}
	c.offset, c.indexed, c.subset = 0, false, nil
	if n == 0 {
		return c.position()
	}
	if len(args) != 1 {
		return errors.New("invalid graph filter")
	}
	value, ok := args[0].(string)
	if !ok {
		return c.position()
	} // Let SQLite apply its own NULL and affinity semantics.
	col := n - 1
	idx, ok := c.s.indexes[col]
	if !ok {
		var err error
		if idx, err = c.index(col); err != nil {
			return err
		}
		if c.s.indexes == nil {
			c.s.indexes = make(map[int][]int32)
		}
		c.s.indexes[col] = idx
	}
	at := func(i int32) string { return c.s.rows[i][col].(string) }
	first, _ := slices.BinarySearchFunc(idx, value, func(i int32, v string) int { return strings.Compare(at(i), v) })
	last := first
	for last < len(idx) && at(idx[last]) == value {
		last++
	}
	c.indexed = true
	c.subset = idx[first:last]
	return c.position()
}

// index lists the rows that have text in col by that text. Rows with the same
// text keep their order.
func (c *cursor) index(col int) ([]int32, error) {
	var idx []int32
	for i, row := range c.s.rows {
		c.t.m.work.Indexed++
		if err := c.ctx.Err(); err != nil {
			return nil, err
		}
		if col < 0 || col >= len(row) {
			return nil, errors.New("invalid filter column")
		}
		if _, ok := row[col].(string); ok {
			if idx == nil {
				idx = make([]int32, 0, len(c.s.rows)-i)
			}
			idx = append(idx, int32(i))
		}
	}
	slices.SortFunc(idx, func(a, b int32) int {
		return cmp.Or(strings.Compare(c.s.rows[a][col].(string), c.s.rows[b][col].(string)), cmp.Compare(a, b))
	})
	return idx, nil
}
func (c *cursor) Next() error {
	c.offset++
	return c.position()
}

// Count the first candidate as soon as it is exposed to SQLite. A query
// ending at LIMIT 1 or EXISTS need never call Next.
func (c *cursor) position() error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	if !c.Eof() {
		c.t.m.work.Visited++
	}
	return nil
}
func (c *cursor) Eof() bool {
	if c.indexed {
		return c.offset >= len(c.subset)
	}
	return c.offset >= len(c.s.rows)
}
func (c *cursor) row() (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	if c.Eof() {
		return 0, errors.New("exhausted cursor")
	}
	if c.indexed {
		return int(c.subset[c.offset]), nil
	}
	return c.offset, nil
}
func (c *cursor) Column(col int) (vtab.Value, error) {
	i, err := c.row()
	if err != nil {
		return nil, err
	}
	row := c.s.rows[i]
	if col < 0 || col >= len(row) {
		return nil, errors.New("invalid graph column")
	}
	return row[col], nil
}
func (c *cursor) Rowid() (int64, error) {
	i, err := c.row()
	return int64(i + 1), err
}
func (c *cursor) Close() error {
	c.lease.drop()
	c.lease = nil
	c.ctx = nil
	c.s = nil
	c.subset = nil
	return nil
}
