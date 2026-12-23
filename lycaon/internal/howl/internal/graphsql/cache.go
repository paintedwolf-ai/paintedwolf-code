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
type imageLease struct {
	refs        int
	release     func()
	snapRelease func()
}

func (l *imageLease) retain() {
	if l != nil {
		l.refs++
	}
}

func (l *imageLease) drop() {
	if l == nil {
		return
	}
	l.refs--
	if l.refs > 0 {
		return
	}
	if l.release != nil {
		r := l.release
		l.release = nil
		r()
	}
	if l.snapRelease != nil {
		r := l.snapRelease
		l.snapRelease = nil
		r()
	}
}

type cached struct {
	names    string
	snapshot relation.Snapshot
	scans    map[string]*scan
	lease    *imageLease
}

func (s *scope) clear() {
	s.cache.lease.drop()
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
// is dropped and the statement analyzed again leaving room for the image, so
// the files that fit are kept and the rest are omitted with
// resource_limit. Only when no room remains is every input omitted.
func (m *Module) shed(s *scope, load loader, names []string, loaded relation.Snapshot) (relation.Snapshot, func(), error) {
	limited, ok := s.source.(relation.LimitedSource)
	if !ok {
		return relation.Snapshot{}, nil, graph.ErrLimit
	}
	if trimAll(limited) {
		m.work.Trimmed++
		snapshot, release, err := m.within(s, limited, load, names, loaded)
		if !errors.Is(err, graph.ErrLimit) {
			return snapshot, release, err
		}
		trimAll(limited)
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

// yield releases what earlier statements left with roots this one has not
// read. The roots share one account, so alias would otherwise be left less.
func (m *Module) yield(alias string) {
	reading := map[string]bool{alias: true}
	for key := range m.scans {
		reading[key.alias] = true
	}
	for name, other := range m.aliases {
		if reading[name] {
			continue
		}
		other.clear()
		if limited, ok := other.source.(relation.LimitedSource); ok {
			trimAll(limited)
		}
	}
}

// trimAll releases everything kept for reuse, so what a narrowed statement
// answers never depends on what earlier ones left behind.
func trimAll(limited relation.LimitedSource) bool {
	trimmed := false
	for limited.Trim() {
		trimmed = true
	}
	return trimmed
}

// within reloads leaving room for the image. Parsing may use that room, since
// it ends before the image is built. Omitting a file adds
// its omission rows, so a narrower answer can need a larger image; the room
// then grows to that need and the statement is analyzed again, a bounded
// number of times.
func (m *Module) within(s *scope, limited relation.LimitedSource, load loader, names []string, loaded relation.Snapshot) (relation.Snapshot, func(), error) {
	room, err := m.imageCost(m.statement, loaded)
	for range maxNarrowing {
		if err != nil {
			return relation.Snapshot{}, nil, err
		}
		snapshot, err := load(relation.WithRoom(m.statement, room), names)
		if err == nil && snapshot.ID != loaded.ID {
			err = ErrGeneration
		}
		var need int64
		if err == nil {
			need, err = m.imageCost(m.statement, snapshot)
		}
		if err != nil {
			return relation.Snapshot{}, nil, err
		}
		m.work.Narrowed++
		if need <= room {
			release, err := s.budget.Reserve(m.statement, s.rootID, need)
			return snapshot, release, err
		}
		trimAll(limited)
		room = need
	}
	return relation.Snapshot{}, nil, graph.ErrLimit
}

// loader answers one statement's demand, scoped as its predicates allow.
type loader func(ctx context.Context, names []string) (relation.Snapshot, error)

// maxNarrowing bounds the analyses one statement repeats while narrowing.
const maxNarrowing = 4
