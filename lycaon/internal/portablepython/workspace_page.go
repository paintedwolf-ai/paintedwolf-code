package portablepython

import (
	"encoding/json"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// The reader has already advanced past any row held for the next fetch.
// Its bytes outlive the device request, so hold their reservation with the
// cursor until the next fetch, cursor close or connection teardown.
type workspaceCursor struct {
	*shell.Cursor
	pending []byte
	release func()
}

func (c *workspaceCursor) takePending() []byte {
	row := c.pending
	if row != nil {
		c.release()
		c.pending, c.release = nil, nil
	}
	return row
}

func (c *workspaceCursor) nextRow() ([]byte, error) {
	if held := c.takePending(); held != nil {
		return held, nil
	}
	values, err := c.Next()
	if err != nil || values == nil {
		return nil, err
	}
	return encodeWorkspaceRow(values)
}

func (s *workspaceSession) replyLimit() int {
	return min(workspaceResponse, workspaceTotal-s.usage.Bytes)
}

func (conn *workspaceConnection) clearCursor() {
	if conn.cursor != nil {
		conn.cursor.takePending()
		conn.cursor = nil
		conn.cursorID = ""
	}
}

func (s *workspaceSession) fetch(conn *workspaceConnection, count int) (workspaceReply, error) {
	c := conn.cursor
	var out workspaceReply
	limit := s.replyLimit()
	warning, err := (workspaceReply{Incomplete: true}).pageEnd()
	if err != nil {
		return out, err
	}
	for out.page.count < count {
		row, err := c.nextRow()
		if err != nil {
			return out, err
		}
		if row != nil {
			fits, err := out.addRow(row, c.Incomplete(), recordrelations.DistinctReasons(c.Coverage()), limit)
			if err != nil {
				return out, err
			}
			if !fits {
				if out.page.count > 0 {
					release, err := s.access.Budget.Reserve(s.ctx, "", int64(cap(row)))
					if err != nil {
						return out, err
					}
					c.pending, c.release = row, release
				}
				break
			}
			// Do not advance if we could not report a newly discovered gap.
			if !c.Exhausted {
				if len(out.page.data)+len(warning) > limit {
					break
				}
				continue
			}
		}
		// RETURNING can finish on its last row. Deliver the final counters
		// on the next fetch if they no longer fit beside the rows.
		end := out
		rc, lrid, inTx := c.RowCount, c.LastRowID, conn.reader.InTransaction()
		end.RowCount, end.LastRowID, end.InTransaction = &rc, &lrid, &inTx
		fits, err := end.addRow(nil, c.Incomplete(), recordrelations.DistinctReasons(c.Coverage()), limit)
		if err != nil {
			return out, err
		}
		if fits {
			conn.clearCursor()
			return end, nil
		}
		if out.page.count == 0 {
			return end, nil
		}
		break
	}
	return out, nil
}

// Only the rows are buffered. A step that reaches the end or spills a row
// to the next page can still change what we know about this page.
type workspacePage struct {
	data  []byte
	count int
}

func (r workspaceReply) pageEnd() ([]byte, error) {
	if !r.Done && !r.Incomplete && len(r.IncompleteReasons) == 0 {
		return []byte("]}"), nil
	}
	meta, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	// Close the array and append the remaining object fields.
	return append([]byte("],"), meta[1:]...), nil
}

func (r *workspaceReply) addRow(row []byte, incomplete bool, reasons []string, limit int) (bool, error) {
	p := &r.page
	if p.data == nil {
		p.data = []byte(`{"rows":[`)
	}
	// Size this step without marking the reply. Only the final cursor
	// coverage, including any spill or end step, determines its warning.
	step := *r
	step.Done, step.Incomplete, step.IncompleteReasons = row == nil, incomplete, reasons
	end, err := step.pageEnd()
	if err != nil {
		return false, err
	}
	separator := ""
	if p.count > 0 && row != nil {
		separator = ","
	}
	if len(p.data)+len(separator)+len(row)+len(end) > limit {
		return false, nil // The guest can fetch the end marker separately.
	}
	r.Done = step.Done
	p.data = append(p.data, separator...)
	p.data = append(p.data, row...)
	if row != nil {
		p.count++
	}
	return true, nil
}

func (r workspaceReply) encode(limit int) ([]byte, bool) {
	if r.page.data != nil {
		if r.page.count == 0 && !r.Done {
			return nil, false
		}
		end, err := r.pageEnd()
		data := slices.Concat(r.page.data, end)
		return data, err == nil && len(data) <= limit
	}
	data, err := json.Marshal(r)
	return data, err == nil && len(data) <= limit
}

func encodeWorkspaceRow(row []any) ([]byte, error) {
	values := make([]wireValue, len(row))
	for i, v := range row {
		cell, err := workspaceValue(v)
		if err != nil {
			return nil, err
		}
		values[i] = cell
	}
	return json.Marshal(values)
}
