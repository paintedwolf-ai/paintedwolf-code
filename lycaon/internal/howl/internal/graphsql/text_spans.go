package graphsql

import (
	"hash/fnv"
	"slices"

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

type lineRun struct {
	firstLine int64
	starts    []int64 // packed: (startByte << 1) | lfBit
}

type lineFileSpans struct {
	pinIdx int32
	count  int
	runs   []lineRun
}

func (f *lineFileSpans) record(line, startByte int64, hasLF bool) {
	if f == nil || line <= 0 || startByte < 0 {
		return
	}
	packed := startByte << 1
	if hasLF {
		packed |= 1
	}
	if n := len(f.runs); n > 0 {
		last := &f.runs[n-1]
		endLine := last.firstLine + int64(len(last.starts))
		if line == endLine {
			last.starts = append(last.starts, packed)
			f.count++
			return
		}
		if line > endLine {
			f.runs = append(f.runs, lineRun{firstLine: line, starts: []int64{packed}})
			f.count++
			return
		}
	} else {
		f.runs = append(f.runs, lineRun{firstLine: line, starts: []int64{packed}})
		f.count = 1
		return
	}
	idx, found := slices.BinarySearchFunc(f.runs, line, func(r lineRun, target int64) int {
		if r.firstLine > target {
			return 1
		}
		if r.firstLine+int64(len(r.starts)) <= target {
			return -1
		}
		return 0
	})
	if found {
		f.runs[idx].starts[line-f.runs[idx].firstLine] = packed
		return
	}
	if idx > 0 {
		prev := &f.runs[idx-1]
		if line == prev.firstLine+int64(len(prev.starts)) {
			prev.starts = append(prev.starts, packed)
			f.count++
			return
		}
	}
	f.runs = slices.Insert(f.runs, idx, lineRun{firstLine: line, starts: []int64{packed}})
	f.count++
}

func (f *lineFileSpans) lookup(line int64) (startByte int64, hasLF bool, nextStart int64, hasNext bool, ok bool) {
	idx, found := slices.BinarySearchFunc(f.runs, line, func(r lineRun, target int64) int {
		if r.firstLine > target {
			return 1
		}
		if r.firstLine+int64(len(r.starts)) <= target {
			return -1
		}
		return 0
	})
	if !found {
		return 0, false, 0, false, false
	}
	run := &f.runs[idx]
	off := int(line - run.firstLine)
	packed := run.starts[off]
	startByte = packed >> 1
	hasLF = (packed & 1) != 0
	if off+1 < len(run.starts) {
		nextStart = run.starts[off+1] >> 1
		hasNext = true
	} else if idx+1 < len(f.runs) && f.runs[idx+1].firstLine == line+1 {
		nextStart = f.runs[idx+1].starts[0] >> 1
		hasNext = true
	}
	return startByte, hasLF, nextStart, hasNext, true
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
	pins             []relation.SourcePin
	pinIndex         map[relation.SourcePin]int32
	lineFiles        map[fileSpanKey]*lineFileSpans
	lineFilesByAlias map[string][]*lineFileSpans
	files            map[fileSpanKey]fileSpanEntry
	filePaths        map[string]map[string]struct{}
	defsByID         map[fileSpanKey]defSpanEntry
	defsByAlias      map[string][]defSpanEntry
	defsSeenByAlias  map[fileSpanKey]struct{}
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

func (s *statementSpans) lineFile(alias, path string, pin relation.SourcePin) *lineFileSpans {
	if pin.SourceID == "" || path == "" {
		return nil
	}
	if s.lineFiles == nil {
		s.lineFiles = make(map[fileSpanKey]*lineFileSpans)
		s.lineFilesByAlias = make(map[string][]*lineFileSpans)
	}
	fk := fileSpanKey{alias: alias, path: path}
	if f := s.lineFiles[fk]; f != nil {
		f.pinIdx = s.internPin(pin)
		return f
	}
	f := &lineFileSpans{pinIdx: s.internPin(pin)}
	s.lineFiles[fk] = f
	s.lineFilesByAlias[alias] = append(s.lineFilesByAlias[alias], f)
	return f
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
	wantLen := int64(len(text))
	switch table {
	case "lines":
		var f *lineFileSpans
		if !key.HasPath {
			files := s.lineFilesByAlias[alias]
			if len(files) != 1 {
				return relation.TextSpan{}, false
			}
			f = files[0]
		} else {
			f = s.lineFiles[fileSpanKey{alias: alias, path: key.Path}]
			if f == nil {
				return relation.TextSpan{}, false
			}
		}
		line := key.Line
		if !key.HasLine {
			if f.count != 1 || len(f.runs) != 1 || len(f.runs[0].starts) != 1 {
				return relation.TextSpan{}, false
			}
			line = f.runs[0].firstLine
		}
		startByte, hasLF, nextStart, hasNext, ok := f.lookup(line)
		if !ok {
			return relation.TextSpan{}, false
		}
		pin := s.pins[f.pinIdx]
		endByte := startByte + wantLen
		if startByte < 0 || endByte > pin.EndByte {
			return relation.TextSpan{}, false
		}
		if hasNext {
			sep := int64(2)
			if hasLF {
				sep = 1
			}
			if endByte+sep != nextStart {
				return relation.TextSpan{}, false
			}
		} else if hasLF && endByte+1 > pin.EndByte {
			return relation.TextSpan{}, false
		}
		return relation.TextSpan{
			Source:    pin,
			StartByte: startByte,
			EndByte:   endByte,
			Line:      line,
			HasLF:     hasLF,
			Text:      text,
		}, true

	case "files":
		wantHash := fnv64a(text)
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
		wantHash := fnv64a(text)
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
