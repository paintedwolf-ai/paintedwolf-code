package search

import (
	"crypto/sha256"
	"encoding/hex"

	wire "github.com/lycaon/lycaon/pkg/api"
)

const (
	SourceMessage      = "message"
	SourceTool         = "tool"
	SourceFinding      = "finding"
	SourceArtifact     = "artifact"
	SourceGateEvidence = "gate"
)

const (
	HitKindEvidence = string(wire.SearchHitKindEvidence)
	HitKindMessage  = string(wire.SearchHitKindMessage)
	HitKindClaim    = string(wire.SearchHitKindClaim)
	HitKindFinding  = string(wire.SearchHitKindFinding)
	HitKindWeb      = string(wire.SearchHitKindWeb)
	HitKindCode     = string(wire.SearchHitKindCode)
	HitKindFile     = string(wire.SearchHitKindFile)   // a file whose path matched — a navigation target, not a content match
	HitKindSymbol   = string(wire.SearchHitKindSymbol) // a declaration whose name matched — a navigation target
	HitKindTool     = string(wire.SearchHitKindTool)
	HitKindNetwork  = string(wire.SearchHitKindNetwork) // a host a confined command reached (egress observation)
	HitKindArtifact = string(wire.SearchHitKindArtifact)
	HitKindOutcome  = string(wire.SearchHitKindOutcome)
)

// IsLiveTreeHitKind reports whether kind reads the live working tree rather than indexed session records.
func IsLiveTreeHitKind(kind string) bool {
	return kind == HitKindCode || kind == HitKindFile
}

const SourceCode = "code"

// IndexRow is one projected observation in evidence_index.
type IndexRow struct {
	ID            string
	ProjectID     string
	Source        string
	HitKind       string
	SessionID     string
	RootSessionID string
	MessageID     string
	SourceRef     string
	LegID         string
	WorkflowRunID string
	Handle        string
	// Tool names the producing tool on tool-call and tool-result rows.
	Tool      string
	Kind      string
	Shape     string
	Role      string
	Path      string
	Line      int
	URL       string
	Snippet   string
	Verified  *bool
	HintCode  string
	CheckID   string
	Trust     string
	Verdict   string
	Truncated bool
	Untrusted bool
	TS        string
}

// RowID returns a deterministic evidence_index primary key.
func RowID(source, sourceRef, suffix string) string {
	sum := sha256.Sum256([]byte(source + "\x00" + sourceRef + "\x00" + suffix))
	return hex.EncodeToString(sum[:16])
}
