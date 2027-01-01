package recordsql

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"modernc.org/sqlite/vtab"
)

// rowidColumn is the number SQLite gives the rowid in a constraint.
const rowidColumn = -1

// costMissing keeps a plan without a required value last. When SQLite has
// no other plan, Filter reports the missing value instead of reading.
const costMissing = 1e12

// readPlan is what BestIndex hands to Filter: the columns of the leading
// arguments, the lower bounds or the limit and offset that follow them, and the
// order.
type readPlan struct {
	Patterns []bool  `json:"p,omitempty"`
	Equal    []int   `json:"e,omitempty"`
	Above    []bound `json:"a,omitempty"`
	Limit    bool    `json:"l,omitempty"`
	Offset   bool    `json:"o,omitempty"`
	Order    []order `json:"b,omitempty"`
}

// bound is a lower bound on a visible integer column.
type bound struct {
	Column  int  `json:"c"`
	AtLeast bool `json:"e,omitempty"`
}

type order struct {
	Column int  `json:"c"`
	Desc   bool `json:"d,omitempty"`
}

// BestIndex consumes every usable equality, and every lower bound on a visible
// integer column. Omit stays false, so SQLite rechecks each constraint against
// the returned rows.
func (t *table) BestIndex(info *vtab.IndexInfo) error {
	pinned := map[int]bool{}
	var plan readPlan
	arg := 0
	_, writable := t.writable()
	for i, c := range info.Constraints {
		if !c.Usable || c.Op != vtab.OpEQ || pinned[c.Column] || c.Column >= len(t.rel.object.Columns) {
			continue
		}
		if c.Column == rowidColumn && writable {
			pinned[c.Column] = true
			info.Constraints[i].ArgIndex = arg
			arg++
			plan.Equal = append(plan.Equal, c.Column)
			continue
		}
		if c.Column < 0 {
			continue
		}
		if t.rel.object.Columns[c.Column].Type == "TEXT" && c.Collation != "" && c.Collation != "BINARY" {
			continue
		}
		pinned[c.Column] = true
		info.Constraints[i].ArgIndex = arg
		if t.rel.object.Columns[c.Column].Hidden {
			info.Constraints[i].Omit = true
		}
		arg++
		plan.Equal = append(plan.Equal, c.Column)
	}
	t.planFirst(info, &plan, arg)
	if !plan.Limit {
		for i, c := range info.Constraints {
			if !c.Usable || c.Column < 0 || c.Column >= len(t.rel.object.Columns) || c.Op != vtab.OpLIKE && c.Op != vtab.OpGLOB {
				continue
			}
			if t.rel.object.Columns[c.Column].Name == t.rel.catalog.Pattern {
				info.Constraints[i].ArgIndex = arg
				arg++
				plan.Patterns = append(plan.Patterns, c.Op == vtab.OpGLOB)
			}
		}
		t.planBounds(info, &plan, arg)
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	info.IdxStr = string(encoded)
	info.EstimatedCost, info.EstimatedRows = 1000, 1000
	if len(plan.Equal) > 0 {
		info.EstimatedCost, info.EstimatedRows = 10, 10
	}
	if t.missing(pinned) != "" {
		info.IdxNum = 1
		info.EstimatedCost = costMissing
	}
	return nil
}

// planFirst takes the statement's limit when every other condition is one the
// reader is given. With any other condition SQLite drops rows after the read,
// and the first rows read are not the first rows of the answer.
func (t *table) planFirst(info *vtab.IndexInfo, plan *readPlan, arg int) {
	limit, offset := -1, -1
	for i, c := range info.Constraints {
		switch {
		case c.Op == vtab.OpLIMIT && c.Usable:
			limit = i
		case c.Op == vtab.OpOFFSET && c.Usable:
			offset = i
		case c.ArgIndex < 0, c.Column == rowidColumn:
			return
		}
	}
	if limit < 0 {
		return
	}
	for _, by := range info.OrderBy {
		if by.Column < 0 || by.Column >= len(t.rel.object.Columns) {
			return
		}
		plan.Order = append(plan.Order, order{Column: by.Column, Desc: by.Desc})
	}
	plan.Limit = true
	info.Constraints[limit].ArgIndex = arg
	if offset >= 0 {
		plan.Offset = true
		info.Constraints[offset].ArgIndex = arg + 1
	}
}

// planBounds tells the reader each lower bound. A reader does not filter by it,
// so a statement with one never hands over its limit.
func (t *table) planBounds(info *vtab.IndexInfo, plan *readPlan, arg int) {
	bounded := map[int]bool{}
	for i, c := range info.Constraints {
		if !c.Usable || (c.Op != vtab.OpGT && c.Op != vtab.OpGE) || bounded[c.Column] || c.Column < 0 || c.Column >= len(t.rel.object.Columns) {
			continue
		}
		if column := t.rel.object.Columns[c.Column]; column.Type != "INTEGER" || column.Hidden {
			continue
		}
		bounded[c.Column] = true
		info.Constraints[i].ArgIndex = arg
		arg++
		plan.Above = append(plan.Above, bound{Column: c.Column, AtLeast: c.Op == vtab.OpGE})
	}
}

func (t *table) missing(pinned map[int]bool) string {
	for _, q := range t.rel.catalog.Requires {
		if !pinned[t.rel.object.Position(q.Column)] {
			return q.Column
		}
	}
	return ""
}

// request decodes a plan and its arguments. A rowid is not the reader's to
// compare, so it is returned apart from the request.
func (t *table) request(encoded string, vals []vtab.Value) (req recordrelations.Request, rowid *int64, err error) {
	cols := t.rel.object.Columns
	req = recordrelations.Request{Equal: map[string]any{}, Above: map[string]int64{}}
	var plan readPlan
	if err := json.Unmarshal([]byte(encoded), &plan); err != nil {
		return req, nil, fmt.Errorf("invalid record filter: %w", err)
	}
	args := len(plan.Equal) + len(plan.Patterns) + len(plan.Above)
	for _, given := range []bool{plan.Limit, plan.Offset} {
		if given {
			args++
		}
	}
	if args != len(vals) {
		return req, nil, errors.New("invalid record filter")
	}
	for i, col := range plan.Equal {
		if col == rowidColumn {
			if id, ok := vals[i].(int64); ok {
				rowid = &id
			}
			continue
		}
		if col < 0 || col >= len(cols) {
			return req, nil, errors.New("invalid record filter")
		}
		req.Equal[cols[col].Name] = vals[i]
		if text, ok := vals[i].(string); ok && t.m.stated[text] {
			req.Stated = append(req.Stated, cols[col].Name)
		}
	}
	for i, glob := range plan.Patterns {
		if text, ok := vals[len(plan.Equal)+i].(string); ok {
			req.Patterns = append(req.Patterns, recordrelations.Pattern{Text: text, Glob: glob})
		}
	}
	for i, by := range plan.Above {
		if by.Column < 0 || by.Column >= len(cols) {
			return req, nil, errors.New("invalid record filter")
		}
		// A bound of another type orders by SQLite's rules, which SQLite applies.
		if above, ok := vals[len(plan.Equal)+len(plan.Patterns)+i].(int64); ok && above > math.MinInt64 {
			if by.AtLeast {
				above--
			}
			req.Above[cols[by.Column].Name] = above
		}
	}
	req.Columns = t.m.readCols[t.rel.object.Name]
	if !plan.Limit {
		return req, rowid, nil
	}
	count, whole := vals[len(plan.Equal)].(int64)
	var skip int64
	if plan.Offset {
		var ok bool
		skip, ok = vals[len(plan.Equal)+1].(int64)
		whole = whole && ok
	}
	skip = max(skip, 0)
	// SQLite reads a negative limit as no limit.
	if !whole || count < 0 || count > math.MaxInt64-skip {
		return req, rowid, nil
	}
	req.First = &recordrelations.First{Count: count + skip}
	for _, by := range plan.Order {
		if by.Column < 0 || by.Column >= len(cols) {
			return req, nil, errors.New("invalid record order")
		}
		req.First.By = append(req.First.By, recordrelations.Order{Column: cols[by.Column].Name, Desc: by.Desc})
	}
	return req, rowid, nil
}
