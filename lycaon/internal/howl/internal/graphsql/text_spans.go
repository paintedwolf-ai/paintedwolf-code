package graphsql

import (
	"hash/fnv"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// TextRowKey carries the unmodified identity columns present on one emitted
// row of lines, files, or definitions so the host binds each row to its own
// source range rather than to whatever a cursor scanned last.
type TextRowKey struct {
	Path          string
	HasPath       bool
	Line          int64
	HasLine       bool
	ID            string
	HasID         bool
	Col           int64
	HasCol        bool
	Name          string
	HasName       bool
	QualifiedName string
	HasQualified  bool
	Kind          string
	HasKind       bool
	FileVersion   string
	HasVersion    bool
}

type lineSpanKey struct {
	alias string
	path  string
	line  int64
}

type lineSpanEntry struct {
	pinIdx    int32
	startByte int64
	endByte   int64
	hasLF     bool
	textHash  uint64
}

type fileSpanKey struct {
	alias string
	path  string
}

type fileSpanEntry struct {
	pinIdx   int32
	endByte  int64
	textHash uint64
}

type defSpanRecord struct {
	id            string
	name          string
	qualifiedName string
	kind          string
	path          string
	line          int64
	col           int64
	fileVersion   string
	pin           relation.SourcePin
	startByte     int64
	endByte       int64
	text          string
}

type defSpanEntry struct {
	id            string
	name          string
	qualifiedName string
	kind          string
	path          string
	line          int64
	col           int64
	fileVersion   string
	pinIdx        int32
	startByte     int64
	endByte       int64
	textHash      uint64
}

type statementSpans struct {
	pins            []relation.SourcePin
	pinIndex        map[relation.SourcePin]int32
	lines           map[lineSpanKey]lineSpanEntry
	linePaths       map[string]map[string]struct{}
	lineNumbers     map[fileSpanKey]map[int64]struct{}
	files           map[fileSpanKey]fileSpanEntry
	filePaths       map[string]map[string]struct{}
	defsByID        map[fileSpanKey]defSpanEntry
	defsByAlias     map[string][]defSpanEntry
	defsSeenByAlias map[fileSpanKey]struct{}
}

func newStatementSpans() *statementSpans {
	return &statementSpans{}
}

func (s *statementSpans) internPin(pin relation.SourcePin) int32 {
	if s.pinIndex == nil {
		s.pinIndex = make(map[relation.SourcePin]int32)
	}
	if idx, ok := s.pinIndex[pin]; ok {
		return idx
	}
	idx := int32(len(s.pins))
	s.pins = append(s.pins, pin)
	s.pinIndex[pin] = idx
	return idx
}

func (s *statementSpans) recordLine(alias, path string, pin relation.SourcePin, line, startByte, endByte int64, hasLF bool, text string) {
	if pin.SourceID == "" || path == "" || line <= 0 {
		return
	}
	if s.lines == nil {
		s.lines = make(map[lineSpanKey]lineSpanEntry)
		s.linePaths = make(map[string]map[string]struct{})
		s.lineNumbers = make(map[fileSpanKey]map[int64]struct{})
	}
	s.lines[lineSpanKey{alias: alias, path: path, line: line}] = lineSpanEntry{
		pinIdx:    s.internPin(pin),
		startByte: startByte,
		endByte:   endByte,
		hasLF:     hasLF,
		textHash:  fnv64a(text),
	}
	if s.linePaths[alias] == nil {
		s.linePaths[alias] = make(map[string]struct{})
	}
	s.linePaths[alias][path] = struct{}{}
	fk := fileSpanKey{alias: alias, path: path}
	if s.lineNumbers[fk] == nil {
		s.lineNumbers[fk] = make(map[int64]struct{})
	}
	s.lineNumbers[fk][line] = struct{}{}
}

func (s *statementSpans) recordFile(alias, path string, pin relation.SourcePin, endByte int64, text string) {
	if pin.SourceID == "" || path == "" {
		return
	}
	if s.files == nil {
		s.files = make(map[fileSpanKey]fileSpanEntry)
		s.filePaths = make(map[string]map[string]struct{})
	}
	s.files[fileSpanKey{alias: alias, path: path}] = fileSpanEntry{
		pinIdx:   s.internPin(pin),
		endByte:  endByte,
		textHash: fnv64a(text),
	}
	if s.filePaths[alias] == nil {
		s.filePaths[alias] = make(map[string]struct{})
	}
	s.filePaths[alias][path] = struct{}{}
}

func (s *statementSpans) recordDef(alias string, rec defSpanRecord) {
	if rec.pin.SourceID == "" || rec.id == "" {
		return
	}
	if s.defsByID == nil {
		s.defsByID = make(map[fileSpanKey]defSpanEntry)
		s.defsByAlias = make(map[string][]defSpanEntry)
		s.defsSeenByAlias = make(map[fileSpanKey]struct{})
	}
	entry := defSpanEntry{
		id:            rec.id,
		name:          rec.name,
		qualifiedName: rec.qualifiedName,
		kind:          rec.kind,
		path:          rec.path,
		line:          rec.line,
		col:           rec.col,
		fileVersion:   rec.fileVersion,
		pinIdx:        s.internPin(rec.pin),
		startByte:     rec.startByte,
		endByte:       rec.endByte,
		textHash:      fnv64a(rec.text),
	}
	fk := fileSpanKey{alias: alias, path: rec.id}
	s.defsByID[fk] = entry
	if _, seen := s.defsSeenByAlias[fk]; !seen {
		s.defsSeenByAlias[fk] = struct{}{}
		s.defsByAlias[alias] = append(s.defsByAlias[alias], entry)
	}
}

func (s *statementSpans) lookup(alias, table string, key TextRowKey, text string) (relation.TextSpan, bool) {
	if s == nil {
		return relation.TextSpan{}, false
	}
	wantHash := fnv64a(text)
	wantLen := int64(len(text))
	switch table {
	case "lines":
		path := key.Path
		if !key.HasPath {
			if paths := s.linePaths[alias]; len(paths) == 1 {
				for p := range paths {
					path = p
				}
			} else {
				return relation.TextSpan{}, false
			}
		}
		line := key.Line
		if !key.HasLine {
			if nums := s.lineNumbers[fileSpanKey{alias: alias, path: path}]; len(nums) == 1 {
				for ln := range nums {
					line = ln
				}
			} else {
				return relation.TextSpan{}, false
			}
		}
		entry, ok := s.lines[lineSpanKey{alias: alias, path: path, line: line}]
		if !ok || entry.endByte-entry.startByte != wantLen || entry.textHash != wantHash {
			return relation.TextSpan{}, false
		}
		return relation.TextSpan{
			Source:    s.pins[entry.pinIdx],
			StartByte: entry.startByte,
			EndByte:   entry.endByte,
			Line:      line,
			HasLF:     entry.hasLF,
			Text:      text,
		}, true

	case "files":
		path := key.Path
		if !key.HasPath {
			if paths := s.filePaths[alias]; len(paths) == 1 {
				for p := range paths {
					path = p
				}
			} else {
				return relation.TextSpan{}, false
			}
		}
		entry, ok := s.files[fileSpanKey{alias: alias, path: path}]
		if !ok || entry.endByte != wantLen || entry.textHash != wantHash {
			return relation.TextSpan{}, false
		}
		return relation.TextSpan{
			Source:    s.pins[entry.pinIdx],
			StartByte: 0,
			EndByte:   entry.endByte,
			Text:      text,
		}, true

	case "definitions":
		matches := func(e defSpanEntry) bool {
			if e.endByte-e.startByte != wantLen || e.textHash != wantHash {
				return false
			}
			if key.HasID && e.id != key.ID {
				return false
			}
			if key.HasPath && e.path != key.Path {
				return false
			}
			if key.HasLine && e.line != key.Line {
				return false
			}
			if key.HasCol && e.col != key.Col {
				return false
			}
			if key.HasName && e.name != key.Name {
				return false
			}
			if key.HasQualified && e.qualifiedName != key.QualifiedName {
				return false
			}
			if key.HasKind && e.kind != key.Kind {
				return false
			}
			if key.HasVersion && e.fileVersion != key.FileVersion {
				return false
			}
			return true
		}
		if key.HasID {
			entry, ok := s.defsByID[fileSpanKey{alias: alias, path: key.ID}]
			if !ok || !matches(entry) {
				return relation.TextSpan{}, false
			}
			return relation.TextSpan{
				Source:    s.pins[entry.pinIdx],
				StartByte: entry.startByte,
				EndByte:   entry.endByte,
				Text:      text,
			}, true
		}
		var found defSpanEntry
		count := 0
		for _, entry := range s.defsByAlias[alias] {
			if matches(entry) {
				found = entry
				count++
				if count > 1 {
					return relation.TextSpan{}, false
				}
			}
		}
		if count != 1 {
			return relation.TextSpan{}, false
		}
		return relation.TextSpan{
			Source:    s.pins[found.pinIdx],
			StartByte: found.startByte,
			EndByte:   found.endByte,
			Text:      text,
		}, true
	}
	return relation.TextSpan{}, false
}

func fnv64a(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}
