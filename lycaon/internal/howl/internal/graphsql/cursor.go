package graphsql

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"strings"

	"modernc.org/sqlite/vtab"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

var indexedColumns = [...]string{"callee_id", "caller_id", "callee", "path"}

type table struct {
	m   *Module
	key tableKey
	obj schema.Object
}

func (t *table) BestIndex(info *vtab.IndexInfo) error {
	if t.key.name == "lines" {
		if s := t.m.scans[t.key]; s == nil || s.streaming {
			return linesBestIndex(info)
		}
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
		return &linesCursor{m: t.m, s: s, key: t.key, ts: s.textSource, ctx: t.m.statement}, nil
	}
	s.lease.retain()
	return &cursor{t: t, s: s, lease: s.lease, ctx: t.m.statement}, nil
}
func (t *table) Disconnect() error { return nil }
func (t *table) Destroy() error    { return nil }

type cursor struct {
	t             *table
	s             *scan
	lease         *imageLease
	ctx           context.Context
	subset        []int32
	indexed       bool
	useOverlay    bool
	overlayRows   [][]any
	overlayIDs    []int64
	offset        int
	lazyPath      string
	lazyText      string
	lazyVersion   string
	lazyActualSHA string
	lazyPin       relation.SourcePin
	lazyOK        bool
}

func (c *cursor) Filter(n int, _ string, args []vtab.Value) error {
	ctx := c.ctx
	if err := ctx.Err(); err != nil {
		return err
	}
	c.offset, c.indexed, c.subset = 0, false, nil
	c.useOverlay, c.overlayRows, c.overlayIDs = false, nil, nil
	if n == 0 {
		c.buildOverlay(0, "")
		return c.position()
	}
	if len(args) != 1 {
		return errors.New("invalid graph filter")
	}
	value, ok := args[0].(string)
	if !ok {
		c.buildOverlay(0, "")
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
	c.buildOverlay(n, value)
	return c.position()
}

func (c *cursor) buildOverlay(idxNum int, filterVal string) {
	if _, writable := c.t.writable(); !writable || c.t.m.staging == nil {
		return
	}
	st := c.t.m.staging
	alias, name := c.t.key.alias, c.t.key.name
	appendBase := func(row []any) {
		rid := st.stableBaseRowID(alias, name, stableCodeKey(name, row))
		st.recordBaseRow(alias, name, rid, row)
		overlaid, alive := st.overlayBaseRow(alias, name, rid, row)
		if !alive {
			return
		}
		c.overlayRows = append(c.overlayRows, overlaid)
		c.overlayIDs = append(c.overlayIDs, rid)
	}
	if c.indexed {
		for _, idx := range c.subset {
			appendBase(c.s.rows[idx])
		}
	} else {
		for _, row := range c.s.rows {
			appendBase(row)
		}
	}
	for _, ins := range st.stagedInsertsFor(alias, name) {
		row := c.t.stagedInsertSlice(ins.edit)
		if row == nil {
			continue
		}
		if idxNum > 0 {
			col := idxNum - 1
			if col < len(row) {
				if s, ok := row[col].(string); !ok || s != filterVal {
					continue
				}
			}
		}
		c.overlayRows = append(c.overlayRows, row)
		c.overlayIDs = append(c.overlayIDs, ins.rowID)
	}
	c.useOverlay = true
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
	if c.useOverlay {
		return c.offset >= len(c.overlayRows)
	}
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
	var row []any
	if c.useOverlay {
		if err := c.ctx.Err(); err != nil {
			return nil, err
		}
		if c.Eof() {
			return nil, errors.New("exhausted cursor")
		}
		row = c.overlayRows[c.offset]
	} else {
		i, err := c.row()
		if err != nil {
			return nil, err
		}
		row = c.s.rows[i]
	}
	if col < 0 || col >= len(row) {
		return nil, errors.New("invalid graph column")
	}
	if row[col] == nil && c.s.textSource != nil {
		switch {
		case c.t.key.name == "files" && col == 3:
			path, _ := row[0].(string)
			v, err := c.lazyFileContent(path)
			if err == nil && c.useOverlay && v != nil {
				c.t.m.staging.updateBaseRowCol(c.t.key.alias, c.t.key.name, c.overlayIDs[c.offset], col, v)
			}
			return v, err
		case c.t.key.name == "definitions" && col == 8:
			v, err := c.lazyDefinitionBody(row)
			if err == nil && c.useOverlay && v != nil {
				c.t.m.staging.updateBaseRowCol(c.t.key.alias, c.t.key.name, c.overlayIDs[c.offset], col, v)
			}
			return v, err
		}
	}
	return row[col], nil
}

func (c *cursor) loadLazyFile(path string) (bool, error) {
	if c.lazyPath == path {
		return c.lazyOK, nil
	}
	c.lazyPath = path
	c.lazyText = ""
	c.lazyVersion = ""
	c.lazyActualSHA = ""
	c.lazyPin = relation.SourcePin{}
	c.lazyOK = false
	explicit := c.s.isNamedPath(path)
	tf, ok, omitted, err := c.s.textSource.OpenText(c.ctx, path, explicit)
	if omitted {
		c.t.m.linesPartial = true
	}
	if err != nil {
		c.t.m.recordFailure(err)
		return false, err
	}
	if !ok || tf.Reader == nil {
		return false, nil
	}
	data, readErr := io.ReadAll(tf.Reader)
	closeErr := tf.Reader.Close()
	if readErr != nil {
		c.t.m.recordFailure(readErr)
		return false, readErr
	}
	if closeErr != nil {
		c.t.m.recordFailure(closeErr)
		return false, closeErr
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return false, nil
	}
	sum := sha256.Sum256(data)
	c.lazyText = string(data)
	c.lazyVersion = tf.FileVersion
	c.lazyActualSHA = hex.EncodeToString(sum[:])
	c.lazyPin = tf.Pin
	c.lazyOK = true
	return true, nil
}

func (c *cursor) lazyFileContent(path string) (vtab.Value, error) {
	if path == "" {
		return nil, nil
	}
	loaded, err := c.loadLazyFile(path)
	if err != nil || !loaded {
		return nil, err
	}
	c.t.m.recordFileSpan(c.t.key.alias, path, c.lazyPin, int64(len(c.lazyText)), c.lazyText)
	return c.lazyText, nil
}

func (c *cursor) lazyDefinitionBody(row []any) (vtab.Value, error) {
	id, _ := row[0].(string)
	if id == "" || c.s.defSpans == nil {
		return nil, nil
	}
	span, ok := c.s.defSpans[id]
	if !ok || span.Path == "" {
		return nil, nil
	}
	loaded, err := c.loadLazyFile(span.Path)
	if err != nil || !loaded {
		return nil, err
	}
	// Slice only from the exact bytes the span was measured in. If the file
	// changed between analysis and read, or the reader redacted/altered bytes
	// so offsets no longer match, omit the body and mark the answer incomplete.
	if span.FileVersion == "" || c.lazyVersion != span.FileVersion || c.lazyActualSHA != span.FileVersion {
		c.t.m.linesPartial = true
		return nil, nil
	}
	if span.StartByte < 0 || span.EndByte < span.StartByte || span.EndByte > len(c.lazyText) {
		c.t.m.linesPartial = true
		return nil, nil
	}
	body := c.lazyText[span.StartByte:span.EndByte]
	strAt := func(idx int) string {
		if idx < len(row) {
			s, _ := row[idx].(string)
			return s
		}
		return ""
	}
	intAt := func(idx int) int64 {
		if idx < len(row) {
			n, _ := asInt64(row[idx])
			return n
		}
		return 0
	}
	c.t.m.recordDefSpan(c.t.key.alias, defSpanRecord{
		id:            id,
		name:          strAt(1),
		qualifiedName: strAt(2),
		kind:          strAt(3),
		path:          strAt(4),
		line:          intAt(5),
		col:           intAt(6),
		fileVersion:   strAt(9),
		pin:           c.lazyPin,
		startByte:     int64(span.StartByte),
		endByte:       int64(span.EndByte),
		text:          body,
	})
	return body, nil
}
func (c *cursor) Rowid() (int64, error) {
	if c.useOverlay {
		if err := c.ctx.Err(); err != nil {
			return 0, err
		}
		if c.Eof() {
			return 0, errors.New("exhausted cursor")
		}
		return c.overlayIDs[c.offset], nil
	}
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
	c.lazyVersion = ""
	c.lazyActualSHA = ""
	c.lazyPin = relation.SourcePin{}
	c.lazyOK = false
	return nil
}
