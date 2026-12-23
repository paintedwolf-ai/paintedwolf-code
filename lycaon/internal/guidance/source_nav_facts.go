package guidance

import (
	"context"
	"maps"
)

// SourceNavStructuralUnit mirrors one parsed structural unit carried within a
// single invocation so capture and post-invoke evaluation do not re-parse the
// same authorized file revision twice.
type SourceNavStructuralUnit struct {
	Kind      string
	Name      string
	NameLine  int
	FirstLine int
	LastLine  int
	StartByte int
	EndByte   int
	Named     bool
}

// SourceNavParsedUnits binds a successful per-invocation parse to the exact
// authorized (RootID, ViewID, Path, Revision) identity it came from.
type SourceNavParsedUnits struct {
	RootID            string
	ViewID            string
	Path              string
	Revision          string
	Language          string
	Units             []SourceNavStructuralUnit
	UnitsTruncated    bool
	Callables         []SourceNavCallable
	DeclarationCounts map[string]int
}

// SourceNavCallable is one callable declaration and the lines it spans.
type SourceNavCallable struct {
	Name      string
	FirstLine int
	LastLine  int
}

// SourceNavReadWindow describes one exact contiguous source slice delivered to
// the model from one authorized file revision.
type SourceNavReadWindow struct {
	RootID      string
	ViewID      string
	Path        string
	Revision    string
	FirstLine   int
	LastLine    int
	Clipped     bool
	SourceBytes []byte
	ParsedUnits *SourceNavParsedUnits `json:"-"`
}

// SourceNavCommittedWrite describes one attributable committed source mutation
// from a pinned before revision to a committed after revision in the same view.
// Missing bytes (nil slice with Absent=false) are distinct from an authorized
// empty file (non-nil empty slice) and from a pinned absent file (Absent=true).
type SourceNavCommittedWrite struct {
	RootID         string
	ViewID         string
	Path           string
	BeforeRevision string
	AfterRevision  string
	BeforeAbsent   bool
	AfterAbsent    bool
	BeforeBytes    []byte
	AfterBytes     []byte
}

// SourceNavDirectory lists what one directory shows to the caller who read in
// it. Counts are meaningful only when Known.
type SourceNavDirectory struct {
	Files         int
	Dirs          int
	Known         bool
	Truncated     bool
	SampleNames   []string
	NearestGuides []string
}

// SourceNavAreaRead describes one authorized source read observation used for
// first-area directory context, including guest-only Python reads.
type SourceNavAreaRead struct {
	RootID            string
	ViewID            string
	Dir               string
	Path              string
	Revision          string
	FirstLine         int
	LastLine          int
	ObservedLines     int
	Generated         bool
	Language          string
	DeclaredCallables []string
	// Directory lists Dir under the read's own authority. It runs only for the
	// one area a note is about.
	Directory func(context.Context) SourceNavDirectory `json:"-"`
}

type sourceNavReadCacheKey struct {
	rootID   string
	viewID   string
	path     string
	revision string
}

type sourceNavReadCacheEntry struct {
	size        int
	sourceBytes []byte
	parsed      *SourceNavParsedUnits
}

// SourceNavObservation carries typed source navigation facts from tool
// execution and settlement to post-invoke OAR evaluation. InvocationID binds
// attribution to one tool call; TurnID and CallerID scope per-turn read unions
// and deduplication independently of InvocationID.
type SourceNavObservation struct {
	InvocationID string
	TurnID       string
	CallerID     string
	Reads        []SourceNavReadWindow
	Writes       []SourceNavCommittedWrite
	AreaReads    []SourceNavAreaRead
	readCache    map[sourceNavReadCacheKey]sourceNavReadCacheEntry
}

// LookupReadCache returns the invocation-scoped cached source bytes and parsed
// units for one exact (rootID, viewID, path, revision) tuple in O(1) time.
func (o *SourceNavObservation) LookupReadCache(rootID, viewID, path, revision string) ([]byte, *SourceNavParsedUnits, bool) {
	if o == nil || o.readCache == nil {
		return nil, nil, false
	}
	entry, ok := o.readCache[sourceNavReadCacheKey{rootID: rootID, viewID: viewID, path: path, revision: revision}]
	return entry.sourceBytes, entry.parsed, ok
}

// ParsedBytes is the amount of source parsed for this invocation so far.
func (o *SourceNavObservation) ParsedBytes() int {
	total := 0
	for _, entry := range o.readCache {
		total += entry.size
	}
	return total
}

func mergeReadCaches(a, b map[sourceNavReadCacheKey]sourceNavReadCacheEntry) map[sourceNavReadCacheKey]sourceNavReadCacheEntry {
	if len(a) == 0 {
		return maps.Clone(b)
	}
	out := maps.Clone(a)
	for key, entry := range b {
		if existing, ok := out[key]; !ok || existing.parsed == nil {
			out[key] = entry
		}
	}
	return out
}

// StoreReadCache records invocation-scoped source bytes and optional parsed
// units for one exact (rootID, viewID, path, revision) tuple.
func (o *SourceNavObservation) StoreReadCache(rootID, viewID, path, revision string, size int, sourceBytes []byte, parsed *SourceNavParsedUnits) {
	if o == nil {
		return
	}
	if o.readCache == nil {
		o.readCache = make(map[sourceNavReadCacheKey]sourceNavReadCacheEntry)
	}
	o.readCache[sourceNavReadCacheKey{rootID: rootID, viewID: viewID, path: path, revision: revision}] = sourceNavReadCacheEntry{
		size:        size,
		sourceBytes: sourceBytes,
		parsed:      parsed,
	}
}

// Empty reports whether no source navigation observations were recorded.
func (o SourceNavObservation) Empty() bool {
	return len(o.Reads) == 0 && len(o.Writes) == 0 && len(o.AreaReads) == 0
}

// Merge combines observations from staged tool execution and settlement while
// preserving invocation-scoped facts without duplicating identical invocation IDs.
func (o SourceNavObservation) Merge(other SourceNavObservation) SourceNavObservation {
	if other.Empty() {
		return o
	}
	if o.Empty() {
		return other
	}
	if o.InvocationID != "" && other.InvocationID != "" && o.InvocationID == other.InvocationID {
		out := SourceNavObservation{
			InvocationID: o.InvocationID,
			TurnID:       o.TurnID,
			CallerID:     o.CallerID,
			Reads:        mergeDistinctReadWindows(o.Reads, other.Reads),
			Writes:       mergeDistinctCommittedWrites(o.Writes, other.Writes),
			AreaReads:    mergeDistinctAreaReads(o.AreaReads, other.AreaReads),
			readCache:    mergeReadCaches(o.readCache, other.readCache),
		}
		if out.TurnID == "" {
			out.TurnID = other.TurnID
		}
		if out.CallerID == "" {
			out.CallerID = other.CallerID
		}
		return out
	}
	out := SourceNavObservation{
		InvocationID: o.InvocationID,
		TurnID:       o.TurnID,
		CallerID:     o.CallerID,
		Reads:        append(append([]SourceNavReadWindow(nil), o.Reads...), other.Reads...),
		Writes:       append(append([]SourceNavCommittedWrite(nil), o.Writes...), other.Writes...),
		AreaReads:    append(append([]SourceNavAreaRead(nil), o.AreaReads...), other.AreaReads...),
		readCache:    mergeReadCaches(o.readCache, other.readCache),
	}
	if out.InvocationID == "" {
		out.InvocationID = other.InvocationID
	}
	if out.TurnID == "" {
		out.TurnID = other.TurnID
	}
	if out.CallerID == "" {
		out.CallerID = other.CallerID
	}
	return out
}

type readWindowMergeKey struct {
	rootID, viewID, path, revision string
	firstLine, lastLine            int
	clipped                        bool
}

func mergeDistinctReadWindows(a, b []SourceNavReadWindow) []SourceNavReadWindow {
	if len(a) == 0 {
		return append([]SourceNavReadWindow(nil), b...)
	}
	if len(b) == 0 {
		return append([]SourceNavReadWindow(nil), a...)
	}
	out := append(make([]SourceNavReadWindow, 0, len(a)+len(b)), a...)
	index := make(map[readWindowMergeKey]int, len(out))
	for i, w := range out {
		k := readWindowMergeKey{w.RootID, w.ViewID, w.Path, w.Revision, w.FirstLine, w.LastLine, w.Clipped}
		index[k] = i
	}
	for _, w := range b {
		k := readWindowMergeKey{w.RootID, w.ViewID, w.Path, w.Revision, w.FirstLine, w.LastLine, w.Clipped}
		if idx, exists := index[k]; exists {
			if out[idx].ParsedUnits == nil && w.ParsedUnits != nil {
				out[idx].ParsedUnits = w.ParsedUnits
			}
			if len(out[idx].SourceBytes) == 0 && len(w.SourceBytes) > 0 {
				out[idx].SourceBytes = w.SourceBytes
			}
			continue
		}
		index[k] = len(out)
		out = append(out, w)
	}
	return out
}

type committedWriteMergeKey struct {
	rootID, viewID, path, beforeRev, afterRev string
	beforeAbsent, afterAbsent                 bool
}

func mergeDistinctCommittedWrites(a, b []SourceNavCommittedWrite) []SourceNavCommittedWrite {
	if len(a) == 0 {
		return append([]SourceNavCommittedWrite(nil), b...)
	}
	if len(b) == 0 {
		return append([]SourceNavCommittedWrite(nil), a...)
	}
	out := append(make([]SourceNavCommittedWrite, 0, len(a)+len(b)), a...)
	seen := make(map[committedWriteMergeKey]struct{}, len(out))
	for _, w := range out {
		seen[committedWriteMergeKey{w.RootID, w.ViewID, w.Path, w.BeforeRevision, w.AfterRevision, w.BeforeAbsent, w.AfterAbsent}] = struct{}{}
	}
	for _, w := range b {
		k := committedWriteMergeKey{w.RootID, w.ViewID, w.Path, w.BeforeRevision, w.AfterRevision, w.BeforeAbsent, w.AfterAbsent}
		if _, exists := seen[k]; exists {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, w)
	}
	return out
}

type areaReadMergeKey struct {
	rootID, viewID, dir, path, revision string
	firstLine, lastLine                 int
}

func mergeDistinctAreaReads(a, b []SourceNavAreaRead) []SourceNavAreaRead {
	if len(a) == 0 {
		return append([]SourceNavAreaRead(nil), b...)
	}
	if len(b) == 0 {
		return append([]SourceNavAreaRead(nil), a...)
	}
	out := append(make([]SourceNavAreaRead, 0, len(a)+len(b)), a...)
	index := make(map[areaReadMergeKey]int, len(out))
	for i, r := range out {
		index[areaReadMergeKey{r.RootID, r.ViewID, r.Dir, r.Path, r.Revision, r.FirstLine, r.LastLine}] = i
	}
	for _, r := range b {
		k := areaReadMergeKey{r.RootID, r.ViewID, r.Dir, r.Path, r.Revision, r.FirstLine, r.LastLine}
		if idx, exists := index[k]; exists {
			out[idx] = mergeAreaReadMetadata(out[idx], r)
			continue
		}
		index[k] = len(out)
		out = append(out, r)
	}
	return out
}

func mergeAreaReadMetadata(base, extra SourceNavAreaRead) SourceNavAreaRead {
	if extra.ObservedLines > base.ObservedLines {
		base.ObservedLines = extra.ObservedLines
	}
	base.Generated = base.Generated || extra.Generated
	if base.Directory == nil {
		base.Directory = extra.Directory
	}
	if base.Language == "" && extra.Language != "" {
		base.Language = extra.Language
	}
	if len(extra.DeclaredCallables) > len(base.DeclaredCallables) {
		base.DeclaredCallables = append([]string(nil), extra.DeclaredCallables...)
	}
	return base
}
