package evidence

import "github.com/lycaon/lycaon/internal/projectroot"

// LineRange is an inclusive 1-based line interval observed by a read tool.
type LineRange struct {
	Start int
	End   int
}

// Record is one runtime evidence row: tool observation (Handle set) or gate row (GateType set).
type Record struct {
	SourceDelivery *SourceDelivery // exact delivered native window; never execution input
	RecordID       string          `json:"record_id,omitempty"`
	Handle         string          // kind#ordinal, e.g. read#3
	Origin         Origin          `json:"-"`
	Kind           string
	Shape          string // evidence shape id (file_region, url, …)
	// Fidelity describes capture quality, independent of content trust.
	Fidelity   string
	SourceTool string // registry tool name that produced this record
	// SupersededBy changes path lookup currency, never exact handle identity.
	SupersededBy string `json:"-"`
	Survey       bool   // true for survey-grade observations
	Truncated    bool   // body capture exceeded EvidenceCaptureBodyCapBytes
	Path         string // scope-relative when the tool touched a rooted path; normalized unrooted token otherwise
	RootID       string // root ID of Path; empty for unrooted tokens
	LineRanges   []LineRange
	Body         []string // result lines for excerpt verification
	URL          string   // primary observed URL

	Surface          string // dom | tui | http
	ArtifactID       string
	FrameIndex       int         // positive values identify temporal frames
	UntrustedContent bool        // true when this record delivered untrusted external content to the model
	Custody          FileCustody // workspace file custody state and cross-kind replacement sequence

	grepLines      map[string]map[int]string // grep kind: path → line → content
	paths          recordPaths               // indexed paths and their identity
	urls           recordURLs                // addresses beyond the primary URL
	sourceRowIndex *int

	// Gate/inspector fields — populated when GateType != "" (scan verify/security rows).
	GateType       string         `json:"type,omitempty"`
	Slot           string         `json:"slot,omitempty"`
	RunID          string         `json:"run_id,omitempty"`
	GateVerdict    string         `json:"verdict,omitempty"`
	Summary        string         `json:"summary,omitempty"`
	Artifacts      map[string]any `json:"artifacts,omitempty"`
	InspectorAgent string         `json:"inspector_agent,omitempty"`
	GateModel      string         `json:"model,omitempty"`
	Attempt        int            `json:"attempt,omitempty"`
	HeadSHA        string         `json:"head_sha,omitempty"`
	RecordedAt     string         `json:"at,omitempty"` // RFC3339 in gate JSONL
}

// Origin names the call that made a record whose handle no message lists.
type Origin struct {
	// Handle is the one the call's message lists.
	Handle string `json:",omitempty"`
	// SessionID is set when that message is in another session.
	SessionID string `json:",omitempty"`
	// ProgramID is the command program that recorded this while it ran.
	ProgramID string `json:",omitempty"`
}

// recordPaths holds the paths a record is indexed under.
type recordPaths struct {
	touched []string          // additional normalized paths for ByPath index
	tiers   map[string]string // normalized path → trust tier at capture
	// owners maps a stored key to every root it was observed under, unless that
	// is RootID alone; an empty root marks an unrooted token.
	owners map[string][]string
	// display is each file's session-folder token, stamped at write and load
	// time against the session's active root.
	display map[PathIdentity]string
}

// recordURLs is the addresses a result carried beyond its primary URL.
type recordURLs struct {
	touched []string          // every URL named by the result
	titles  map[string]string // URL → page title the tool reported
	shown   []string          // addresses a read page displayed; not sources
}

// FileCustody tracks workspace file custody provenance and the per-session
// monotonic sequence number for whole-file custody replacement records.
type FileCustody struct {
	External bool // true when this record placed or read external content in a workspace path
	// Tree marks the record's paths as directories: every file below one holds
	// this custody until a later whole-file record on that file replaces it.
	Tree bool
	Seq  int // positive monotonic per-session sequence when ReplacesWholeFileCustody is true
	// CoversUpTo, when non-nil, bounds which earlier custody sequence numbers
	// this record can supersede. A nil value is a legacy record covering up to
	// its own Seq.
	CoversUpTo *int
}

// ShowedLineNumbers reports whether the output behind this record let its reader
// see line numbers. Only program output can have hidden them.
func (r Record) ShowedLineNumbers() bool {
	return r.SourceDelivery == nil || r.SourceDelivery.LineNumbered
}

// IsGate reports whether rec is an inspector gate row.
func (r Record) IsGate() bool { return r.GateType != "" }

// HasExternalCustody reports whether r placed or read external content in a workspace path.
func (r Record) HasExternalCustody() bool { return r.Custody.External }

// CustodySeq returns the monotonic per-session sequence number for whole-file custody replacement.
func (r Record) CustodySeq() int { return r.Custody.Seq }

// SetCustodySeq stamps the monotonic per-session whole-file custody replacement sequence on r.
func (r *Record) SetCustodySeq(seq int) {
	if r != nil && seq > 0 {
		r.Custody.Seq = seq
	}
}

// SourceRowIndex returns the original 0-based row position in a highlight or anchor array.
func (r Record) SourceRowIndex() (int, bool) {
	if r.sourceRowIndex == nil {
		return 0, false
	}
	return *r.sourceRowIndex, true
}

func (r *Record) setSourceRowIndex(idx int) {
	if r != nil && idx >= 0 {
		r.sourceRowIndex = &idx
	}
}

// EffectiveCoversUpTo returns the highest earlier custody sequence number that
// r can supersede. Legacy records without an explicit bound cover up to Seq.
func (r Record) EffectiveCoversUpTo() int {
	if r.Custody.CoversUpTo != nil {
		return *r.Custody.CoversUpTo
	}
	return r.Custody.Seq
}

// Ledger is the handle-keyed evidence ledger for citation grounding.
type Ledger struct {
	pending           map[string]FileOrigin
	Handles           map[string]Record   // handle → record (single store)
	ByPath            map[string][]string // normalized path → handles (newest last)
	byPathOrder       map[string][]string // normalized path → handles in chronological assembly order
	PathFidelity      map[string]string   // normalized path → trust tier (structured wins)
	handleOrder       []string            // stable (kind, ordinal) order for HandlesSorted
	observationOrder  []string            // chronological assembly order for HandlesNewestFirst
	unavailableBodies map[string]struct{} // handles whose persisted body blobs failed verification at load
	ownWrites         map[string][]string // normalized path → digests of what this session itself stored there
	ownAreas          projectroot.SessionAreas
}

// OffenderReport is the bounded reject display for hint templates.
type OffenderReport struct {
	Count   int
	Sample  string
	Omitted int
}
