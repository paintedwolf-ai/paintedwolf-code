package graphsql

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"

	"modernc.org/sqlite/vtab"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

const (
	linesColPath    = 0
	linesColLine    = 1
	linesColText    = 2
	linesColVersion = 3
)

const (
	linesBitPath     int64 = 1 << 0
	linesBitLineEQ   int64 = 1 << 1
	linesBitLineGE   int64 = 1 << 2
	linesBitLineGT   int64 = 1 << 3
	linesBitLineLE   int64 = 1 << 4
	linesBitLineLT   int64 = 1 << 5
	linesBitTextLike int64 = 1 << 6
)

func linesBestIndex(info *vtab.IndexInfo) error {
	info.EstimatedRows = 50000
	info.EstimatedCost = 50000

	const numSlots = 7
	slotIdx := [numSlots]int{-1, -1, -1, -1, -1, -1, -1}

	for i, c := range info.Constraints {
		if !c.Usable {
			continue
		}
		switch c.Column {
		case linesColPath:
			if c.Op == vtab.OpEQ && c.Collation == "BINARY" && slotIdx[0] < 0 {
				slotIdx[0] = i
			}
		case linesColLine:
			switch c.Op {
			case vtab.OpEQ:
				if slotIdx[1] < 0 {
					slotIdx[1] = i
				}
			case vtab.OpGE:
				if slotIdx[2] < 0 {
					slotIdx[2] = i
				}
			case vtab.OpGT:
				if slotIdx[3] < 0 {
					slotIdx[3] = i
				}
			case vtab.OpLE:
				if slotIdx[4] < 0 {
					slotIdx[4] = i
				}
			case vtab.OpLT:
				if slotIdx[5] < 0 {
					slotIdx[5] = i
				}
			}
		case linesColText:
			if c.Op == vtab.OpLIKE && slotIdx[6] < 0 {
				slotIdx[6] = i
			}
		}
	}

	var idxNum int64
	argIdx := 0
	for slot := 0; slot < numSlots; slot++ {
		ci := slotIdx[slot]
		if ci < 0 {
			continue
		}
		idxNum |= 1 << slot
		info.Constraints[ci].ArgIndex = argIdx
		// Never set Omit=true on LIKE or bounds so SQLite always enforces exact
		// SQL affinity, NULL, and LIKE semantics.
		argIdx++
	}
	info.IdxNum = idxNum
	if idxNum&linesBitPath != 0 {
		if idxNum&linesBitLineEQ != 0 {
			info.EstimatedCost = 2
			info.EstimatedRows = 1
		} else {
			info.EstimatedCost = 10
			info.EstimatedRows = 100
		}
	}
	if len(info.OrderBy) > 0 {
		info.OrderByConsumed = linesOrderBySatisfied(info.OrderBy, idxNum&linesBitPath != 0)
	}
	return nil
}

// linesOrderBySatisfied reports whether the cursor's natural (path ASC, line ASC)
// emission order satisfies info.OrderBy. When singlePath is true, path is
// constant so ORDER BY line (or path ASC/DESC, line ASC) is also satisfied.
func linesOrderBySatisfied(orderBy []vtab.OrderBy, singlePath bool) bool {
	if len(orderBy) == 0 {
		return false
	}
	i := 0
	if orderBy[i].Column == linesColPath {
		if !singlePath && orderBy[i].Desc {
			return false
		}
		i++
	} else if !singlePath {
		return false
	}
	if i == len(orderBy) {
		return true
	}
	return i == len(orderBy)-1 && orderBy[i].Column == linesColLine && !orderBy[i].Desc
}

type linesCursor struct {
	m               *Module
	s               *scan
	key             tableKey
	ts              relation.TextSource
	ctx             context.Context
	pathConstrained bool
	paths           []string
	pathIdx         int
	minLine         int64
	maxLine         int64
	likeNeedle      []byte

	file      relation.TextFile
	reader    *bufio.Reader
	fileOpen  bool
	byteOff   int64
	curLineNo int64
	curPathID int64
	lineSpans *lineFileSpans

	lineNo    int64
	lineText  string
	lineStart int64
	lineHasLF bool
	rowid     int64
	eof       bool

	stagedInserts []stagedCodeEdit
	stagedIdx     int
	inStaged      bool
}

func (c *linesCursor) Filter(idxNum int, _ string, args []vtab.Value) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	c.closeFile()
	c.pathConstrained = false
	c.paths = nil
	c.pathIdx = 0
	c.minLine = 1
	c.maxLine = 0
	c.likeNeedle = nil
	c.rowid = 0
	c.eof = false
	c.stagedInserts = nil
	c.stagedIdx = 0
	c.inStaged = false

	bits := int64(idxNum)
	argPos := 0
	nextArg := func() vtab.Value {
		if argPos >= len(args) {
			return nil
		}
		v := args[argPos]
		argPos++
		return v
	}

	if bits&linesBitPath != 0 {
		v := nextArg()
		if v == nil {
			c.eof = true
			return nil
		}
		if path, ok := v.(string); ok {
			c.pathConstrained = true
			c.paths = []string{path}
		}
	}
	if bits&linesBitLineEQ != 0 {
		v := nextArg()
		if v == nil {
			c.eof = true
			return nil
		}
		if n, ok := asInt64(v); ok {
			if n < 1 {
				c.eof = true
				return nil
			}
			c.minLine = max(c.minLine, n)
			if c.maxLine == 0 || n < c.maxLine {
				c.maxLine = n
			}
		}
	}
	if bits&linesBitLineGE != 0 {
		v := nextArg()
		if v == nil {
			c.eof = true
			return nil
		}
		if n, ok := asInt64(v); ok {
			if n > c.minLine {
				c.minLine = n
			}
		}
	}
	if bits&linesBitLineGT != 0 {
		v := nextArg()
		if v == nil {
			c.eof = true
			return nil
		}
		if n, ok := asInt64(v); ok {
			if n+1 > c.minLine {
				c.minLine = n + 1
			}
		}
	}
	if bits&linesBitLineLE != 0 {
		v := nextArg()
		if v == nil {
			c.eof = true
			return nil
		}
		if n, ok := asInt64(v); ok {
			if n < 1 {
				c.eof = true
				return nil
			}
			if c.maxLine == 0 || n < c.maxLine {
				c.maxLine = n
			}
		}
	}
	if bits&linesBitLineLT != 0 {
		v := nextArg()
		if v == nil {
			c.eof = true
			return nil
		}
		if n, ok := asInt64(v); ok {
			if n <= 1 {
				c.eof = true
				return nil
			}
			if c.maxLine == 0 || n-1 < c.maxLine {
				c.maxLine = n - 1
			}
		}
	}
	if bits&linesBitTextLike != 0 {
		v := nextArg()
		if v == nil {
			c.eof = true
			return nil
		}
		if pattern, ok := v.(string); ok {
			c.likeNeedle = extractASCIILikeNeedle(pattern)
		}
	}
	if c.maxLine > 0 && c.minLine > c.maxLine {
		c.eof = true
		return nil
	}

	if !c.pathConstrained {
		paths, partial, err := c.ts.ListTextPaths(c.ctx)
		if partial {
			c.m.linesPartial = true
		}
		if err != nil {
			c.m.recordFailure(err)
			return err
		}
		c.paths = paths
	}
	return c.advance()
}

func (c *linesCursor) Next() error {
	if c.eof {
		return nil
	}
	return c.advance()
}

func (c *linesCursor) advance() error {
	for {
		if err := c.ctx.Err(); err != nil {
			return err
		}
		if c.inStaged {
			for c.stagedIdx < len(c.stagedInserts) {
				st := c.stagedInserts[c.stagedIdx]
				c.stagedIdx++
				if c.pathConstrained && !slices.Contains(c.paths, st.edit.Path) {
					continue
				}
				if st.edit.Line < c.minLine || (c.maxLine > 0 && st.edit.Line > c.maxLine) {
					continue
				}
				if len(c.likeNeedle) > 0 && !containsFoldASCII([]byte(st.edit.NewText), c.likeNeedle) {
					continue
				}
				c.file = relation.TextFile{Path: st.edit.Path, FileVersion: st.edit.FileVersion}
				c.lineNo = st.edit.Line
				c.lineText = st.edit.NewText
				c.lineStart = 0
				c.lineHasLF = false
				c.lineSpans = nil
				c.rowid = st.rowID
				c.m.work.Visited++
				return nil
			}
			c.eof = true
			return nil
		}
		if !c.fileOpen {
			opened, err := c.openNextFile()
			if err != nil {
				return err
			}
			if !opened {
				if _, writable := c.m.isWritable(c.key.alias, "lines"); writable && c.m.staging != nil {
					c.stagedInserts = c.m.staging.stagedInsertsFor(c.key.alias, "lines")
					c.stagedIdx = 0
					c.inStaged = true
					continue
				}
				c.eof = true
				return nil
			}
		}
		raw, err := c.reader.ReadSlice('\n')
		var line []byte
		if errors.Is(err, bufio.ErrBufferFull) {
			// Long line exceeding buffer size: assemble into a temporary slice.
			buf := append([]byte(nil), raw...)
			for errors.Is(err, bufio.ErrBufferFull) {
				raw, err = c.reader.ReadSlice('\n')
				buf = append(buf, raw...)
			}
			line = buf
		} else {
			line = raw
		}
		if err != nil && !errors.Is(err, io.EOF) {
			c.closeFile()
			c.m.recordFailure(err)
			return err
		}
		if len(line) == 0 && errors.Is(err, io.EOF) {
			c.closeFile()
			continue
		}
		if bytes.IndexByte(line, 0) >= 0 {
			// Binary content encountered mid-stream: skip remainder of this file.
			c.closeFile()
			continue
		}
		c.curLineNo++
		start := c.byteOff
		c.byteOff += int64(len(line))

		hasLF := false
		body := line
		if len(body) > 0 && body[len(body)-1] == '\n' {
			hasLF = true
			body = body[:len(body)-1]
			if len(body) > 0 && body[len(body)-1] == '\r' {
				hasLF = false
				body = body[:len(body)-1]
			}
		}

		if errors.Is(err, io.EOF) {
			// Keep file metadata for Column() on this final line; close on next advance.
			if c.file.Reader != nil {
				_ = c.file.Reader.Close()
				c.file.Reader = nil
			}
		}

		if c.maxLine > 0 && c.curLineNo > c.maxLine {
			c.closeFile()
			continue
		}
		if c.curLineNo < c.minLine {
			if c.file.Reader == nil {
				c.closeFile()
			}
			continue
		}
		if len(c.likeNeedle) > 0 && !c.m.HasStagedEdits() && !containsFoldASCII(body, c.likeNeedle) {
			if c.file.Reader == nil {
				c.closeFile()
			}
			continue
		}

		c.lineNo = c.curLineNo
		c.lineText = string(body)
		c.lineStart = start
		c.lineHasLF = hasLF
		c.rowid = (c.curPathID << 32) | c.lineNo
		if c.file.Reader == nil {
			c.fileOpen = false
		}
		if _, writable := c.m.isWritable(c.key.alias, "lines"); writable && c.m.staging != nil {
			rid := c.m.staging.stableBaseRowID(c.key.alias, "lines", c.file.Path+"\x00"+strconv.FormatInt(c.lineNo, 10))
			base := []any{c.file.Path, c.lineNo, c.lineText, c.file.FileVersion}
			c.m.staging.recordBaseRow(c.key.alias, "lines", rid, base)
			overlaid, alive := c.m.staging.overlayBaseRow(c.key.alias, "lines", rid, base)
			if !alive {
				continue
			}
			c.lineText, _ = overlaid[linesColText].(string)
			c.rowid = rid
		}
		c.m.work.Visited++
		return nil
	}
}

func (c *linesCursor) openNextFile() (bool, error) {
	for c.pathIdx < len(c.paths) {
		if err := c.ctx.Err(); err != nil {
			return false, err
		}
		path := c.paths[c.pathIdx]
		c.pathIdx++
		tf, ok, omitted, err := c.ts.OpenText(c.ctx, path, c.s.isNamedPath(path))
		if omitted {
			c.m.linesPartial = true
		}
		if err != nil {
			c.m.recordFailure(err)
			return false, err
		}
		if !ok || tf.Reader == nil {
			continue
		}
		c.file = tf
		if c.reader == nil {
			c.reader = bufio.NewReaderSize(tf.Reader, 64<<10)
		} else {
			c.reader.Reset(tf.Reader)
		}
		c.fileOpen = true
		c.byteOff = 0
		c.curLineNo = 0
		c.curPathID = c.m.linePathID(c.key.alias, tf.Path)
		c.lineSpans = nil
		return true, nil
	}
	return false, nil
}

func (c *linesCursor) closeFile() {
	if c.file.Reader != nil {
		_ = c.file.Reader.Close()
		c.file.Reader = nil
	}
	c.fileOpen = false
	c.lineSpans = nil
}

func (c *linesCursor) Eof() bool { return c.eof }

func (c *linesCursor) Column(col int) (vtab.Value, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	if c.eof {
		return nil, errors.New("exhausted cursor")
	}
	switch col {
	case linesColPath:
		return c.file.Path, nil
	case linesColLine:
		return c.lineNo, nil
	case linesColText:
		if c.lineSpans == nil {
			c.lineSpans = c.m.lineSpansForFile(c.key.alias, c.file.Path, c.file.Pin)
		}
		c.lineSpans.record(c.lineNo, c.lineStart, c.lineHasLF)
		return c.lineText, nil
	case linesColVersion:
		return c.file.FileVersion, nil
	default:
		return nil, errors.New("invalid graph column")
	}
}

func (c *linesCursor) Rowid() (int64, error) {
	if c.eof {
		return 0, errors.New("exhausted cursor")
	}
	return c.rowid, nil
}

func (c *linesCursor) Close() error {
	c.closeFile()
	c.reader = nil
	c.paths = nil
	c.ctx = nil
	c.ts = nil
	return nil
}

func asInt64(v vtab.Value) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int32:
		return int64(x), true
	case int:
		return int64(x), true
	default:
		return 0, false
	}
}

// extractASCIILikeNeedle returns the longest pure-ASCII literal run (lowercased)
// from a SQLite LIKE pattern, or nil if none exists. SQLite's built-in LIKE
// folds ASCII A-Z to a-z, so any matching line must contain this needle.
func extractASCIILikeNeedle(pattern string) []byte {
	var best string
	start := 0
	for i := 0; i <= len(pattern); i++ {
		if i == len(pattern) || pattern[i] == '%' || pattern[i] == '_' || pattern[i] >= 0x80 {
			if i-start > len(best) {
				best = pattern[start:i]
			}
			start = i + 1
		}
	}
	if len(best) == 0 {
		return nil
	}
	return []byte(strings.ToLower(best))
}

// containsFoldASCII reports whether haystack contains lowercased ASCII needle
// under ASCII case-folding, with zero allocations.
func containsFoldASCII(haystack, needle []byte) bool {
	n := len(needle)
	if n == 0 {
		return true
	}
	if len(haystack) < n {
		return false
	}
	first := needle[0]
	firstUpper := first
	if first >= 'a' && first <= 'z' {
		firstUpper = first - ('a' - 'A')
	}
	limit := len(haystack) - n
	for i := 0; i <= limit; i++ {
		b := haystack[i]
		if b != first && b != firstUpper {
			continue
		}
		matched := true
		for j := 1; j < n; j++ {
			hb := haystack[i+j]
			if hb >= 'A' && hb <= 'Z' {
				hb += 'a' - 'A'
			}
			if hb != needle[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}
