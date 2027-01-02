package graphsql

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"modernc.org/sqlite/vtab"
)

var indexedColumns = [...]string{"callee_id", "caller_id", "callee", "path"}

type table struct {
	m   *Module
	key tableKey
	obj interface{ Position(string) int }
}

func (t *table) BestIndex(info *vtab.IndexInfo) error {
	if t.key.name == "lines" {
		return linesBestIndex(info)
	}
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
	if s.streaming && t.key.name == "lines" {
		return &linesCursor{m: t.m, key: t.key, ts: s.textSource, ctx: t.m.statement}, nil
	}
	s.lease.retain()
	return &cursor{t: t, s: s, lease: s.lease, ctx: t.m.statement}, nil
}
func (t *table) Disconnect() error { return nil }
func (t *table) Destroy() error    { return nil }

type cursor struct {
	t        *table
	s        *scan
	lease    *imageLease
	ctx      context.Context
	subset   []int32
	indexed  bool
	offset   int
	lazyPath string
	lazyText string
	lazyPin  toolcontract.SourcePin
	lazyOK   bool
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
	if row[col] == nil && c.s.textSource != nil {
		switch {
		case c.t.key.name == "files" && col == 3:
			path, _ := row[0].(string)
			return c.lazyFileContent(path)
		case c.t.key.name == "definitions" && col == 8:
			id, _ := row[0].(string)
			return c.lazyDefinitionBody(id)
		}
	}
	return row[col], nil
}

func (c *cursor) loadLazyFile(path string) (string, toolcontract.SourcePin, bool, error) {
	if c.lazyPath == path {
		return c.lazyText, c.lazyPin, c.lazyOK, nil
	}
	c.lazyPath = path
	c.lazyText = ""
	c.lazyPin = toolcontract.SourcePin{}
	c.lazyOK = false
	explicit := c.indexed || (c.s.explicitPath != "" && c.s.explicitPath == path)
	tf, ok, omitted, err := c.s.textSource.OpenText(c.ctx, path, explicit)
	if omitted {
		c.t.m.linesPartial = true
	}
	if err != nil {
		c.t.m.recordFailure(err)
		return "", toolcontract.SourcePin{}, false, err
	}
	if !ok || tf.Reader == nil {
		return "", toolcontract.SourcePin{}, false, nil
	}
	data, readErr := io.ReadAll(tf.Reader)
	closeErr := tf.Reader.Close()
	if readErr != nil {
		c.t.m.recordFailure(readErr)
		return "", toolcontract.SourcePin{}, false, readErr
	}
	if closeErr != nil {
		c.t.m.recordFailure(closeErr)
		return "", toolcontract.SourcePin{}, false, closeErr
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", toolcontract.SourcePin{}, false, nil
	}
	c.lazyText = string(data)
	c.lazyPin = tf.Pin
	c.lazyOK = true
	return c.lazyText, c.lazyPin, true, nil
}

func (c *cursor) lazyFileContent(path string) (vtab.Value, error) {
	if path == "" {
		return nil, nil
	}
	text, pin, ok, err := c.loadLazyFile(path)
	if err != nil || !ok {
		return nil, err
	}
	c.t.m.setLastSpan(c.t.key, relation.TextSpan{
		Source:    pin,
		StartByte: 0,
		EndByte:   int64(len(text)),
		Text:      text,
	})
	return text, nil
}

func (c *cursor) lazyDefinitionBody(id string) (vtab.Value, error) {
	if id == "" || c.s.defSpans == nil {
		return nil, nil
	}
	span, ok := c.s.defSpans[id]
	if !ok || span.Path == "" {
		return nil, nil
	}
	text, pin, loaded, err := c.loadLazyFile(span.Path)
	if err != nil || !loaded {
		return nil, err
	}
	if span.StartByte < 0 || span.EndByte < span.StartByte || span.EndByte > len(text) {
		return nil, nil
	}
	body := text[span.StartByte:span.EndByte]
	c.t.m.setLastSpan(c.t.key, relation.TextSpan{
		Source:    pin,
		StartByte: int64(span.StartByte),
		EndByte:   int64(span.EndByte),
		Text:      body,
	})
	return body, nil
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
	c.lazyPath = ""
	c.lazyText = ""
	c.lazyPin = toolcontract.SourcePin{}
	c.lazyOK = false
	return nil
}
