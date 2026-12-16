package graphsql

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Work separates graph preparation from rows processed by SQLite.
type Work struct {
	Validated, Indexed, Visited, Hits int64
}
type cached struct {
	names    string
	snapshot relation.Snapshot
	scans    map[string]*scan
	release  func()
}

func (s *scope) clear() {
	if s.cache.release != nil {
		s.cache.release()
	}
	s.cache = cached{}
}
func (m *Module) Close() {
	m.End()
	for alias := range m.aliases {
		m.Unbind(alias)
	}
}
func (m *Module) Work() Work { return m.work }

// Reserve before allocating validation maps and lookup indexes. Charge all
// potential indexes for admitted relations here, avoiding host calls from
// inside the SQLite cursor. A changed demand releases the previous image.
func (m *Module) reserve(ctx context.Context, s *scope, data relation.Snapshot) (func(), error) {
	var cost int64
	for name, rows := range data.Tables {
		indexes := int64(0)
		for _, column := range indexedColumns {
			if m.objects[name].Position(column) >= 0 {
				indexes++
			}
		}
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			cost += 256 + int64(len(row))*48 + indexes*144
			for _, v := range row {
				if value, ok := v.(string); ok {
					if strings.IndexByte(value, 0) >= 0 {
						return nil, errors.New("NUL in graph text")
					}
					cost += int64(len(value)) * 3
				}
			}
			if cost > 128<<20 {
				return nil, errors.New("graph statement exceeds project memory limit")
			}
		}
	}
	return s.budget.Reserve(ctx, s.rootID, cost)
}
