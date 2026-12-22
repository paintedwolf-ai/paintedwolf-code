package guidance

import "time"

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
	DeclarationCounts map[string]int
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
	DirectFiles       int
	DirectDirs        int
	CountsKnown       bool
	CountsTruncated   bool
	SampleNames       []string
	NearestGuides     []string
	Language          string
	DeclaredCallables []string
}

type sourceNavReadCacheKey struct {
	rootID   string
	viewID   string
	path     string
	revision string
}

type sourceNavReadCacheEntry struct {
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
	// CaptureDeadline records the initial foreground capture deadline; Merge
	// keeps the earliest non-zero deadline without extending it.
	CaptureDeadline time.Time
	// CaptureWorkElapsed tracks actual optional navigation work spent during
	// capture separately from intervening ordinary tool or settlement time.
	// Merge keeps the max for empty or identical-invocation merges and sums
	// across distinct invocations; capture expiry clamps it to the budget so
	// post-invoke evaluation does not retry after timeout or cancellation.
	CaptureWorkElapsed time.Duration
	readCache          map[sourceNavReadCacheKey]sourceNavReadCacheEntry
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

// StoreReadCache records invocation-scoped source bytes and optional parsed
// units for one exact (rootID, viewID, path, revision) tuple.
func (o *SourceNavObservation) StoreReadCache(rootID, viewID, path, revision string, sourceBytes []byte, parsed *SourceNavParsedUnits) {
	if o == nil {
		return
	}
	if o.readCache == nil {
		o.readCache = make(map[sourceNavReadCacheKey]sourceNavReadCacheEntry)
	}
	o.readCache[sourceNavReadCacheKey{rootID: rootID, viewID: viewID, path: path, revision: revision}] = sourceNavReadCacheEntry{
		sourceBytes: sourceBytes,
		parsed:      parsed,
	}
}

// Empty reports whether no source navigation observations were recorded.
func (o SourceNavObservation) Empty() bool {
	return len(o.Reads) == 0 && len(o.Writes) == 0 && len(o.AreaReads) == 0
}

func earlierDeadline(a, b time.Time) time.Time {
	if a.IsZero() {
		return b
	}
	if b.IsZero() || a.Before(b) {
		return a
	}
	return b
}

func maxDuration(a, b time.Duration) time.Duration {
	if b > a {
		return b
	}
	return a
}

// Merge combines observations from staged tool execution and settlement while
// preserving invocation-scoped facts without duplicating identical invocation IDs
// and without dropping or extending an earlier capture deadline or elapsed work.
func (o SourceNavObservation) Merge(other SourceNavObservation) SourceNavObservation {
	deadline := earlierDeadline(o.CaptureDeadline, other.CaptureDeadline)
	if other.Empty() {
		out := o
		out.CaptureDeadline = deadline
		out.CaptureWorkElapsed = maxDuration(o.CaptureWorkElapsed, other.CaptureWorkElapsed)
		return out
	}
	if o.Empty() {
		out := other
		out.CaptureDeadline = deadline
		out.CaptureWorkElapsed = maxDuration(o.CaptureWorkElapsed, other.CaptureWorkElapsed)
		return out
	}
	if o.InvocationID != "" && other.InvocationID != "" && o.InvocationID == other.InvocationID {
		out := SourceNavObservation{
			InvocationID:       o.InvocationID,
			TurnID:             o.TurnID,
			CallerID:           o.CallerID,
			Reads:              mergeDistinctReadWindows(o.Reads, other.Reads),
			Writes:             mergeDistinctCommittedWrites(o.Writes, other.Writes),
			AreaReads:          mergeDistinctAreaReads(o.AreaReads, other.AreaReads),
			CaptureDeadline:    deadline,
			CaptureWorkElapsed: maxDuration(o.CaptureWorkElapsed, other.CaptureWorkElapsed),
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
		InvocationID:       o.InvocationID,
		TurnID:             o.TurnID,
		CallerID:           o.CallerID,
		Reads:              append(append([]SourceNavReadWindow(nil), o.Reads...), other.Reads...),
		Writes:             append(append([]SourceNavCommittedWrite(nil), o.Writes...), other.Writes...),
		AreaReads:          append(append([]SourceNavAreaRead(nil), o.AreaReads...), other.AreaReads...),
		CaptureDeadline:    deadline,
		CaptureWorkElapsed: o.CaptureWorkElapsed + other.CaptureWorkElapsed,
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
	if !base.CountsKnown && extra.CountsKnown {
		base.CountsKnown = true
		base.DirectFiles = extra.DirectFiles
		base.DirectDirs = extra.DirectDirs
		base.CountsTruncated = extra.CountsTruncated
	}
	if len(extra.SampleNames) > len(base.SampleNames) {
		base.SampleNames = append([]string(nil), extra.SampleNames...)
	}
	if len(extra.NearestGuides) > len(base.NearestGuides) {
		base.NearestGuides = append([]string(nil), extra.NearestGuides...)
	}
	if base.Language == "" && extra.Language != "" {
		base.Language = extra.Language
	}
	if len(extra.DeclaredCallables) > len(base.DeclaredCallables) {
		base.DeclaredCallables = append([]string(nil), extra.DeclaredCallables...)
	}
	return base
}
