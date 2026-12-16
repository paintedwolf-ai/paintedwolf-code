package graphsql

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Work separates graph preparation from rows processed by SQLite.
type Work struct {
	Validated, Indexed, Visited, Hits int64
	// Trimmed and Limited count statements admitted only after shedding.
	Trimmed, Limited int64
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
			if cost > maxImage {
				return nil, graph.ErrLimit
			}
		}
	}
	return s.budget.Reserve(ctx, s.rootID, cost)
}

const maxImage = 128 << 20

// ErrGeneration reports that the source published a different generation
// while one statement was reading it.
var ErrGeneration = errors.New("graph generation changed")

// A charged limit never ends a read untyped. Retry once without the source's
// reusable analysis, then publish the inventory with every input omitted.
func (m *Module) shed(s *scope, names []string, loaded relation.Snapshot) (relation.Snapshot, func(), error) {
	limited, ok := s.source.(relation.LimitedSource)
	if !ok {
		return relation.Snapshot{}, nil, graph.ErrLimit
	}
	if limited.Trim() {
		m.work.Trimmed++
		release, err := m.reserve(m.statement, s, loaded)
		if !errors.Is(err, graph.ErrLimit) {
			return loaded, release, err
		}
	}
	snapshot, err := limited.LoadLimited(m.statement, names)
	if err != nil {
		return relation.Snapshot{}, nil, err
	}
	if snapshot.ID != loaded.ID {
		return relation.Snapshot{}, nil, ErrGeneration
	}
	m.work.Limited++
	release, err := m.reserve(m.statement, s, snapshot)
	return snapshot, release, err
}
