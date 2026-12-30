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
	// Trimmed, Narrowed and Limited count statements admitted only after
	// shedding: analysis dropped, files narrowed, every input omitted.
	Trimmed, Narrowed, Limited int64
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

// The source owns and charges the rows it publishes; cursors read them in
// place. SQL charges only what it builds over them: the unique-key sets of
// validation and every lookup index a filter could build. Reserve before
// allocating either, avoiding host calls from inside the SQLite cursor.
// A changed demand releases the previous image.
func (m *Module) reserve(ctx context.Context, s *scope, data relation.Snapshot) (func(), error) {
	cost, err := m.imageCost(ctx, data)
	if err != nil {
		return nil, err
	}
	return s.budget.Reserve(ctx, s.rootID, cost)
}

func (m *Module) imageCost(ctx context.Context, data relation.Snapshot) (int64, error) {
	var cost int64
	for name, rows := range data.Tables {
		o := m.objects[name]
		indexes := int64(0)
		for _, column := range indexedColumns {
			if o.Position(column) >= 0 {
				indexes++
			}
		}
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			for _, v := range row {
				if value, ok := v.(string); ok && strings.IndexByte(value, 0) >= 0 {
					return 0, errors.New("NUL in graph text")
				}
			}
		}
		cost += int64(len(rows))*indexes*indexEntryBytes + o.ValidationBytes(rows)
		if cost > maxImage {
			return 0, graph.ErrLimit
		}
	}
	return cost, nil
}

// indexEntryBytes covers one row's position in a lookup index and, when its
// key is distinct, the map entry. Keys share the row's string.
const indexEntryBytes = 96

const maxImage = 128 << 20

// ErrGeneration reports that the source published a different generation
// while one statement was reading it.
var ErrGeneration = errors.New("graph generation changed")

// A charged limit never ends a read untyped. The source's reusable analysis
// is dropped and the statement analyzed again with the image's room already
// held, so the files that fit are kept and the rest are omitted with
// resource_limit. Only when no room remains is every input omitted.
func (m *Module) shedLoad(s *scope, load loader, names []string) (relation.Snapshot, func(), error) {
	limited, ok := s.source.(relation.LimitedSource)
	if !ok {
		return relation.Snapshot{}, nil, graph.ErrLimit
	}
	if limited.Trim() {
		m.work.Trimmed++
		snapshot, err := load(m.statement, names)
		if err == nil {
			if snapshot.ID == "" || (s.id != "" && s.id != snapshot.ID) {
				return relation.Snapshot{}, nil, ErrGeneration
			}
			release, resErr := m.reserve(m.statement, s, snapshot)
			if errors.Is(resErr, graph.ErrLimit) {
				return m.shed(s, load, names, snapshot)
			}
			return snapshot, release, resErr
		}
		if !errors.Is(err, graph.ErrLimit) {
			return relation.Snapshot{}, nil, err
		}
	}
	return m.loadLimited(s, limited, names, "")
}

func (m *Module) shed(s *scope, load loader, names []string, loaded relation.Snapshot) (relation.Snapshot, func(), error) {
	limited, ok := s.source.(relation.LimitedSource)
	if !ok {
		return relation.Snapshot{}, nil, graph.ErrLimit
	}
	if limited.Trim() {
		m.work.Trimmed++
		snapshot, release, err := m.within(s, limited, load, names, loaded)
		if !errors.Is(err, graph.ErrLimit) {
			return snapshot, release, err
		}
		limited.Trim()
	}
	return m.loadLimited(s, limited, names, loaded.ID)
}

func (m *Module) loadLimited(s *scope, limited relation.LimitedSource, names []string, wantID string) (relation.Snapshot, func(), error) {
	snapshot, err := limited.LoadLimited(m.statement, names)
	if err != nil {
		return relation.Snapshot{}, nil, err
	}
	if snapshot.ID == "" || (wantID != "" && snapshot.ID != wantID) || (s.id != "" && s.id != snapshot.ID) {
		return relation.Snapshot{}, nil, ErrGeneration
	}
	m.work.Limited++
	release, err := m.reserve(m.statement, s, snapshot)
	if errors.Is(err, graph.ErrLimit) && len(snapshot.Tables["diagnostics"]) > 1 {
		compact := collapseLimitedSnapshot(snapshot)
		release, err = m.reserve(m.statement, s, compact)
		if err == nil {
			return compact, release, nil
		}
	}
	return snapshot, release, err
}

// collapseLimitedSnapshot reduces per-file resource_limit rows to one root-level
// omission per affected relation when even the per-file omission tables exceed
// remaining working memory.
func collapseLimitedSnapshot(s relation.Snapshot) relation.Snapshot {
	tables := make(map[string][][]any, len(s.Tables))
	for k, v := range s.Tables {
		tables[k] = v
	}
	var cov [][]any
	var diag [][]any
	seenRel := map[string]bool{}
	for _, r := range s.Tables["coverage"] {
		rel, _ := r[1].(string)
		if rel == "files" {
			cov = append(cov, r)
			continue
		}
		if rel == "" || seenRel[rel] {
			continue
		}
		seenRel[rel] = true
		cov = append(cov, []any{"", rel, int64(0), int64(0), nil})
		diag = append(diag, []any{"resource_limit", "parse", rel, nil, nil, nil, nil, nil, nil})
	}
	tables["coverage"] = cov
	tables["diagnostics"] = diag
	s.Tables = tables
	return s
}

// within reloads with room for the image held first. Omitting a file adds
// its omission rows, so a narrower answer can need a larger image; the room
// then grows to that need and the statement is analyzed again, a bounded
// number of times.
func (m *Module) within(s *scope, limited relation.LimitedSource, load loader, names []string, loaded relation.Snapshot) (relation.Snapshot, func(), error) {
	room, err := m.imageCost(m.statement, loaded)
	for range maxNarrowing {
		if err != nil {
			return relation.Snapshot{}, nil, err
		}
		hold, err := s.budget.Reserve(m.statement, s.rootID, room)
		if err != nil {
			return relation.Snapshot{}, nil, err
		}
		snapshot, err := load(m.statement, names)
		if err == nil && snapshot.ID != loaded.ID {
			err = ErrGeneration
		}
		var need int64
		if err == nil {
			need, err = m.imageCost(m.statement, snapshot)
		}
		if err != nil {
			hold()
			return relation.Snapshot{}, nil, err
		}
		m.work.Narrowed++
		if need <= room {
			return snapshot, hold, nil
		}
		hold()
		limited.Trim()
		room = need
	}
	return relation.Snapshot{}, nil, graph.ErrLimit
}

// loader answers one statement's demand, scoped as its predicates allow.
type loader func(ctx context.Context, names []string) (relation.Snapshot, error)

// maxNarrowing bounds the analyses one statement repeats while narrowing.
const maxNarrowing = 4
