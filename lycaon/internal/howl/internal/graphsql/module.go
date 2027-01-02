// Package graphsql exposes already-authorized facts through read-only
// SQLite cursors. Only the command owner may prepare a new statement.
package graphsql

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"
	"modernc.org/sqlite/vtab"

	"github.com/lycaon/lycaon/internal/howl/internal/evidence"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Module and its cursors run on one pinned SQLite connection.
type Module struct {
	objects      map[string]schema.Object
	aliases      map[string]*scope
	statement    context.Context
	scans        map[tableKey]*scan
	work         Work
	failure      error
	linesPartial bool
	spans        *statementSpans
	namedPaths   map[string]bool
	linePathIDs  map[fileSpanKey]int64
	staging      *codeStagingState
}
type scope struct {
	budget relation.Budget
	rootID string
	cache  cached
	source relation.Source
	id     string
}
type tableKey struct{ alias, name string }
type scan struct {
	projection, digest string
	rows               [][]any
	indexes            map[int][]int32
	lease              *imageLease
	textSource         relation.TextSource
	defSpans           map[string]relation.DefinitionSpan
	streaming          bool
	namedPaths         map[string]bool
}

func (s *scan) isNamedPath(path string) bool {
	return s != nil && path != "" && s.namedPaths[path]
}

func Register(d *sqlite.Driver) (*Module, error) {
	objects, err := schema.Objects()
	if err != nil {
		return nil, err
	}
	m := &Module{objects: make(map[string]schema.Object), aliases: make(map[string]*scope)}
	for _, o := range objects {
		if o.Kind == schema.Graph {
			m.objects[o.Name] = o
		}
	}
	if err := d.RegisterModule(schema.GraphModule, m); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *Module) Bind(alias, rootID string, source relation.Source, budget relation.Budget) error {
	if budget == nil || rootID == "" || alias == "" || alias != strings.ToLower(alias) || source == nil || m.aliases[alias] != nil {
		return errors.New("invalid or duplicate database binding")
	}
	m.aliases[alias] = &scope{source: source, rootID: rootID, budget: budget}
	return nil
}
func (m *Module) Unbind(alias string) {
	if old := m.aliases[alias]; old != nil {
		old.clear()
	}
	delete(m.aliases, alias)
	if m.staging != nil {
		delete(m.staging.writable, strings.ToLower(alias))
	}
}
func (m *Module) Begin(ctx context.Context) {
	m.statement = ctx
	m.scans = make(map[tableKey]*scan)
	m.work = Work{}
	m.failure = nil
	m.linesPartial = false
	m.spans = nil
	m.namedPaths = nil
	m.linePathIDs = nil
}
func (m *Module) End() {
	m.statement = nil
	m.scans = nil
	m.spans = nil
	m.namedPaths = nil
	m.linePathIDs = nil
	for _, root := range m.aliases {
		if root.cache.snapshot.Ephemeral {
			root.clear()
		}
	}
}

// SetNamedPaths records the literal path names stated in the current query
// (WHERE path = '...' or WHERE path IN ('a', 'b')). Any path not in this set
// is treated as a walk rather than an agent-named path.
func (m *Module) SetNamedPaths(paths []string) {
	if len(paths) == 0 {
		m.namedPaths = nil
		return
	}
	named := make(map[string]bool, len(paths))
	for _, p := range paths {
		if p != "" {
			named[p] = true
		}
	}
	m.namedPaths = named
}

// Failure returns the first typed error raised by a virtual table cursor
// during the current statement (such as a path-rule approval refusal).
func (m *Module) Failure() error { return m.failure }

// LinesPartial reports whether a streaming lines scan or lazy text read
// omitted any files or bodies.
func (m *Module) LinesPartial() bool { return m.linesPartial }

// LookupTextSpan binds one emitted row of lines, files, or definitions to the
// exact source span recorded when that row's text cell was read.
func (m *Module) LookupTextSpan(alias, name string, key TextRowKey, text string) (relation.TextSpan, bool) {
	return m.spans.lookup(alias, name, key, text)
}

func (m *Module) recordFailure(err error) {
	if err != nil && m.failure == nil {
		m.failure = err
	}
}

func (m *Module) ensureSpans() *statementSpans {
	if m.spans == nil {
		m.spans = newStatementSpans()
	}
	return m.spans
}

func (m *Module) linePathID(alias, path string) int64 {
	if m.linePathIDs == nil {
		m.linePathIDs = make(map[fileSpanKey]int64)
	}
	k := fileSpanKey{alias: alias, path: path}
	if id, ok := m.linePathIDs[k]; ok {
		return id
	}
	id := int64(len(m.linePathIDs))
	m.linePathIDs[k] = id
	return id
}

func (m *Module) lineSpansForFile(alias, path string, pin relation.SourcePin) *lineFileSpans {
	return m.ensureSpans().lineFile(alias, path, pin)
}

func (m *Module) recordFileSpan(alias, path string, pin relation.SourcePin, endByte int64, text string) {
	m.ensureSpans().recordFile(alias, path, pin, endByte, text)
}

func (m *Module) recordDefSpan(alias string, rec defSpanRecord) {
	m.ensureSpans().recordDef(alias, rec)
}

func (m *Module) effectiveNamedPaths(scope evidence.Scope) map[string]bool {
	if len(m.namedPaths) == 0 && scope.Path == "" {
		return nil
	}
	named := make(map[string]bool, len(m.namedPaths)+1)
	for p := range m.namedPaths {
		named[p] = true
	}
	if scope.Path != "" {
		named[scope.Path] = true
	}
	return named
}

// Load validates an entire relation before publishing even its first row.
// A source can include extra evidence in the returned snapshot. SQL can
// only open relations observed by the statement authorizer.
func (m *Module) Load(ctx context.Context, alias string, names []string, scope evidence.Scope) (relation.Snapshot, error) {
	root := m.aliases[alias]
	if root == nil || m.statement == nil {
		return relation.Snapshot{}, errors.New("unbound graph scope")
	}
	if err := ctx.Err(); err != nil {
		return relation.Snapshot{}, err
	}
	names = slices.Clone(names)
	slices.Sort(names)
	for _, name := range names {
		if _, ok := m.objects[name]; !ok {
			return relation.Snapshot{}, fmt.Errorf("unknown relation %q", name)
		}
	}
	for k := range m.scans {
		if k.alias == alias {
			return relation.Snapshot{}, errors.New("duplicate graph preparation")
		}
	}
	ts, hasText := root.source.(relation.TextSource)
	wantLines := hasText && slices.Contains(names, "lines")
	if wantLines {
		names = slices.DeleteFunc(names, func(n string) bool { return n == "lines" })
	}
	if len(names) == 0 && wantLines {
		return m.loadStreamingLines(alias, root, ts, scope)
	}
	key := strings.Join(names, "/")
	load := root.source.Load
	if len(names) == 1 && alias == "main" {
		if v, ok := root.source.(relation.PathSource); ok && scope.Path != "" && relation.PathLocal(names[0]) {
			key += "\x00path\x00" + scope.Path
			load = func(ctx context.Context, names []string) (relation.Snapshot, error) {
				return v.LoadPath(ctx, names, scope.Path)
			}
		}
		if v, ok := root.source.(relation.PrefixSource); ok && scope.Prefix != "" && key == names[0] {
			key += "\x00prefix\x00" + scope.Prefix
			load = func(ctx context.Context, names []string) (relation.Snapshot, error) {
				return v.LoadPrefix(ctx, names, scope.Prefix)
			}
		}
	}
	questions, direct := root.source.(relation.QuestionSource)
	var asked relation.Question
	if direct && len(names) == 1 && alias == "main" {
		asked = relation.Question{Path: scope.Path, Prefix: scope.Prefix, Callee: scope.Callee, Name: scope.Name, Qualified: scope.Qualified, Module: scope.Module}
		key = fmt.Sprintf("%s\x00%q", key, asked)
	}
	named := m.effectiveNamedPaths(scope)
	if root.cache.names == key && root.cache.scans != nil {
		for name, scan := range root.cache.scans {
			scan.namedPaths = named
			m.scans[tableKey{alias, name}] = scan
		}
		if wantLines {
			m.scans[tableKey{alias, "lines"}] = &scan{
				streaming:  true,
				textSource: ts,
				namedPaths: named,
			}
		}
		m.work.Hits++
		return root.cache.snapshot, nil
	}
	root.clear()
	m.yield(alias)
	var snapshot relation.Snapshot
	var err error
	if direct {
		snapshot, direct, err = questions.LoadQuestion(ctx, names, asked)
	}
	if !direct && err == nil {
		snapshot, err = load(ctx, names)
	}
	if err != nil {
		return relation.Snapshot{}, err
	}
	var snapRelease func()
	if snapshot.Retain != nil {
		snapRelease = snapshot.Retain()
	}
	var release func()
	defer func() {
		if release != nil {
			release()
		}
		if snapRelease != nil {
			snapRelease()
		}
	}()
	if snapshot.ID == "" || (root.id != "" && root.id != snapshot.ID) {
		return relation.Snapshot{}, ErrGeneration
	}
	release, err = m.reserve(ctx, root, snapshot)
	if errors.Is(err, graph.ErrLimit) {
		if snapRelease != nil {
			snapRelease()
			snapRelease = nil
		}
		if direct {
			return relation.Snapshot{}, questions.TooLarge()
		}
		snapshot, release, err = m.shed(ctx, root, load, names, snapshot)
		if err == nil && snapshot.Retain != nil {
			snapRelease = snapshot.Retain()
		}
	}
	if err != nil {
		return relation.Snapshot{}, err
	}
	for name, rows := range snapshot.Tables {
		m.work.Validated += int64(len(rows))
		o, ok := m.objects[name]
		if !ok {
			return relation.Snapshot{}, fmt.Errorf("unknown graph relation %s", name)
		}
		if err := o.Validate(ctx, rows); err != nil {
			return relation.Snapshot{}, err
		}
	}
	metadata := m.objects["snapshot"]
	if rows, ok := snapshot.Tables["snapshot"]; ok && (len(rows) != 1 || rows[0][metadata.Position("schema_version")] != int64(relation.SchemaVersion) || rows[0][metadata.Position("snapshot_id")] != snapshot.ID) {
		return relation.Snapshot{}, errors.New("invalid snapshot metadata")
	}
	for _, name := range names {
		if _, ok := snapshot.Tables[name]; !ok {
			return relation.Snapshot{}, fmt.Errorf("missing graph relation %s", name)
		}
	}
	if err := ctx.Err(); err != nil {
		return relation.Snapshot{}, err
	}
	lease := &imageLease{refs: 1, release: release, snapRelease: snapRelease}
	release, snapRelease = nil, nil
	root.id = snapshot.ID
	root.cache = cached{names: key, lease: lease, scans: map[string]*scan{}, snapshot: snapshot}
	for _, name := range names {
		entry := &scan{
			rows:       snapshot.Tables[name],
			lease:      lease,
			textSource: ts,
			defSpans:   snapshot.DefinitionSpans,
			namedPaths: named,
		}
		m.scans[tableKey{alias, name}] = entry
		root.cache.scans[name] = entry
	}
	if wantLines {
		m.scans[tableKey{alias, "lines"}] = &scan{
			streaming:  true,
			textSource: ts,
			namedPaths: named,
		}
	}
	return snapshot, nil
}

func (m *Module) loadStreamingLines(alias string, root *scope, ts relation.TextSource, scope evidence.Scope) (relation.Snapshot, error) {
	snapID := ts.SnapshotID()
	if snapID == "" || (root.id != "" && root.id != snapID) {
		return relation.Snapshot{}, ErrGeneration
	}
	root.id = snapID
	m.scans[tableKey{alias, "lines"}] = &scan{
		streaming:  true,
		textSource: ts,
		namedPaths: m.effectiveNamedPaths(scope),
	}
	return relation.Snapshot{ID: snapID, Tables: map[string][][]any{}}, nil
}

func (m *Module) Create(c vtab.Context, args []string) (vtab.Table, error) {
	if len(args) == 3 {
		if _, ok := m.objects[args[2]]; !ok {
			return nil, errors.New("unknown graph declaration")
		}
	}
	return m.Connect(c, args)
}

func (m *Module) Connect(c vtab.Context, args []string) (vtab.Table, error) {
	if len(args) != 3 || args[0] != schema.GraphModule || m.aliases[args[1]] == nil {
		return nil, errors.New("invalid module binding")
	}
	o, ok := m.objects[args[2]]
	if !ok {
		return sqlconn.Undeclared(c)
	}
	if err := c.Config(lib.SQLITE_VTAB_INNOCUOUS); err != nil {
		return nil, err
	}
	if err := c.Declare(o.SQL); err != nil {
		return nil, err
	}
	return &table{m, tableKey{args[1], o.Name}, o}, nil
}
