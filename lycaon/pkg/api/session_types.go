package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/pkg/requestframe"
)

// IsWorkerChild reports an isolated worker session spawned from a coordinator parent.
func (s *Session) IsWorkerChild() bool {
	return s != nil && strings.TrimSpace(s.ParentSessionID) != ""
}

// SessionListSort is the sort key for GET /v1/projects/{id}/sessions.
type SessionListSort string

const (
	SessionListSortActivity SessionListSort = "activity"
	SessionListSortCreated  SessionListSort = "created"
	SessionListSortTitle    SessionListSort = "title"
	// SessionListSortPin orders pinned chats by pin_rank; it requires pinned=true.
	SessionListSortPin SessionListSort = "pin"
)

// SessionListOrder is the sort direction for GET /v1/projects/{id}/sessions.
type SessionListOrder string

const (
	SessionListOrderAsc  SessionListOrder = "asc"
	SessionListOrderDesc SessionListOrder = "desc"
)

// DefaultSessionListLimit is the page size when GET .../sessions omits limit.
const DefaultSessionListLimit = 50

// MaxSessionListLimit caps a client-supplied session list page size.
const MaxSessionListLimit = 200

// SessionBackgroundDirectStatus is the liveness of a background direct-IP job.
type SessionBackgroundDirectStatus string

const (
	SessionBackgroundDirectStatusActive  SessionBackgroundDirectStatus = "active"
	SessionBackgroundDirectStatusUnknown SessionBackgroundDirectStatus = "unknown"
)

// AttachmentKind is the routing family the host detected for a stored body.
type AttachmentKind string

const (
	AttachmentKindImage    AttachmentKind = "image"
	AttachmentKindText     AttachmentKind = "text"
	AttachmentKindDocument AttachmentKind = "document"
	AttachmentKindVideo    AttachmentKind = "video"
)

// PromptReferenceKind is the wire enum for PromptReferencePart.kind.
type PromptReferenceKind string

const (
	PromptReferencePathFile       PromptReferenceKind = "path-file"
	PromptReferencePathFolder     PromptReferenceKind = "path-folder"
	PromptReferenceExternalFile   PromptReferenceKind = "external-file"
	PromptReferenceExternalFolder PromptReferenceKind = "external-folder"
	PromptReferenceArtifact       PromptReferenceKind = "artifact"
	PromptReferenceSearchHit      PromptReferenceKind = "search-hit"
)

// PromptReferencePart is the exact discriminated reference union used by
// prompt intake. Exactly one variant must be set.
type PromptReferencePart struct {
	PathFile       *PromptReferencePathFilePart       `json:"-"`
	PathFolder     *PromptReferencePathFolderPart     `json:"-"`
	ExternalFile   *PromptReferenceExternalFilePart   `json:"-"`
	ExternalFolder *PromptReferenceExternalFolderPart `json:"-"`
	Artifact       *PromptReferenceArtifactPart       `json:"-"`
	SearchHit      *PromptReferenceSearchHitPart      `json:"-"`
}

// PromptReferencePathFilePart identifies a whole file or an inclusive line
// range under one attached project root.
type PromptReferencePathFilePart struct {
	Kind      PromptReferenceKind `json:"kind"`
	ProjectID string              `json:"project_id"`
	RootID    string              `json:"root_id,omitempty"`
	Path      string              `json:"path"`
	StartLine int                 `json:"start_line,omitempty"`
	EndLine   int                 `json:"end_line,omitempty"`
}

// PromptReferencePathFolderPart identifies a folder under one attached root.
type PromptReferencePathFolderPart struct {
	Kind      PromptReferenceKind `json:"kind"`
	ProjectID string              `json:"project_id"`
	RootID    string              `json:"root_id,omitempty"`
	Path      string              `json:"path"`
}

// PromptReferenceExternalFilePart identifies an absolute file path outside attached roots.
type PromptReferenceExternalFilePart struct {
	Kind      PromptReferenceKind `json:"kind"`
	ProjectID string              `json:"project_id"`
	Path      string              `json:"path"`
	StartLine int                 `json:"start_line,omitempty"`
	EndLine   int                 `json:"end_line,omitempty"`
}

// PromptReferenceExternalFolderPart identifies an absolute folder path outside attached roots.
type PromptReferenceExternalFolderPart struct {
	Kind      PromptReferenceKind `json:"kind"`
	ProjectID string              `json:"project_id"`
	Path      string              `json:"path"`
}

// PromptReferenceArtifactPart re-links an existing visual artifact.
type PromptReferenceArtifactPart struct {
	Kind       PromptReferenceKind `json:"kind"`
	ProjectID  string              `json:"project_id"`
	ArtifactID string              `json:"artifact_id"`
}

// PromptReferenceSearchHitPart re-serves a stored evidence-index hit.
type PromptReferenceSearchHitPart struct {
	Kind      PromptReferenceKind `json:"kind"`
	ProjectID string              `json:"project_id"`
	SessionID string              `json:"session_id,omitempty"`
	SourceRef string              `json:"source_ref"`
	HitKind   string              `json:"hit_kind,omitempty"`
}

// ProjectID reports the project the active variant belongs to.
func (p PromptReferencePart) ProjectID() string {
	switch {
	case p.PathFile != nil:
		return p.PathFile.ProjectID
	case p.PathFolder != nil:
		return p.PathFolder.ProjectID
	case p.ExternalFile != nil:
		return p.ExternalFile.ProjectID
	case p.ExternalFolder != nil:
		return p.ExternalFolder.ProjectID
	case p.Artifact != nil:
		return p.Artifact.ProjectID
	case p.SearchHit != nil:
		return p.SearchHit.ProjectID
	default:
		return ""
	}
}

// Validate rejects an incomplete or multiply-populated union before use.
func (p PromptReferencePart) Validate() error {
	variants := 0
	if p.PathFile != nil {
		variants++
		if p.PathFile.Kind != PromptReferencePathFile || strings.TrimSpace(p.PathFile.ProjectID) == "" || strings.TrimSpace(p.PathFile.Path) == "" {
			return fmt.Errorf("invalid path-file reference")
		}
	}
	if p.PathFolder != nil {
		variants++
		if p.PathFolder.Kind != PromptReferencePathFolder || strings.TrimSpace(p.PathFolder.ProjectID) == "" || strings.TrimSpace(p.PathFolder.Path) == "" {
			return fmt.Errorf("invalid path-folder reference")
		}
	}
	if p.ExternalFile != nil {
		variants++
		if p.ExternalFile.Kind != PromptReferenceExternalFile || strings.TrimSpace(p.ExternalFile.ProjectID) == "" || strings.TrimSpace(p.ExternalFile.Path) == "" {
			return fmt.Errorf("invalid external-file reference")
		}
	}
	if p.ExternalFolder != nil {
		variants++
		if p.ExternalFolder.Kind != PromptReferenceExternalFolder || strings.TrimSpace(p.ExternalFolder.ProjectID) == "" || strings.TrimSpace(p.ExternalFolder.Path) == "" {
			return fmt.Errorf("invalid external-folder reference")
		}
	}
	if p.Artifact != nil {
		variants++
		if p.Artifact.Kind != PromptReferenceArtifact || strings.TrimSpace(p.Artifact.ProjectID) == "" || strings.TrimSpace(p.Artifact.ArtifactID) == "" {
			return fmt.Errorf("invalid artifact reference")
		}
	}
	if p.SearchHit != nil {
		variants++
		if p.SearchHit.Kind != PromptReferenceSearchHit || strings.TrimSpace(p.SearchHit.ProjectID) == "" || strings.TrimSpace(p.SearchHit.SourceRef) == "" {
			return fmt.Errorf("invalid search-hit reference")
		}
	}
	if variants != 1 {
		return fmt.Errorf("prompt reference must contain exactly one variant")
	}
	return nil
}

// MarshalJSON writes only the selected wire variant.
func (p PromptReferencePart) MarshalJSON() ([]byte, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	switch {
	case p.PathFile != nil:
		return json.Marshal(p.PathFile)
	case p.PathFolder != nil:
		return json.Marshal(p.PathFolder)
	case p.ExternalFile != nil:
		return json.Marshal(p.ExternalFile)
	case p.ExternalFolder != nil:
		return json.Marshal(p.ExternalFolder)
	case p.Artifact != nil:
		return json.Marshal(p.Artifact)
	default:
		return json.Marshal(p.SearchHit)
	}
}

// UnmarshalJSON decodes exactly one kind-specific wire variant. The local
// strict decoder rejects unknown cross-variant fields inside the union.
func (p *PromptReferencePart) UnmarshalJSON(data []byte) error {
	var tag struct {
		Kind PromptReferenceKind `json:"kind"`
	}
	if err := json.Unmarshal(data, &tag); err != nil {
		return err
	}
	decode := func(dst any) error {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		return dec.Decode(dst)
	}
	var out PromptReferencePart
	switch tag.Kind {
	case PromptReferencePathFile:
		var part PromptReferencePathFilePart
		if err := decode(&part); err != nil {
			return err
		}
		out.PathFile = &part
	case PromptReferencePathFolder:
		var part PromptReferencePathFolderPart
		if err := decode(&part); err != nil {
			return err
		}
		out.PathFolder = &part
	case PromptReferenceExternalFile:
		var part PromptReferenceExternalFilePart
		if err := decode(&part); err != nil {
			return err
		}
		out.ExternalFile = &part
	case PromptReferenceExternalFolder:
		var part PromptReferenceExternalFolderPart
		if err := decode(&part); err != nil {
			return err
		}
		out.ExternalFolder = &part
	case PromptReferenceArtifact:
		var part PromptReferenceArtifactPart
		if err := decode(&part); err != nil {
			return err
		}
		out.Artifact = &part
	case PromptReferenceSearchHit:
		var part PromptReferenceSearchHitPart
		if err := decode(&part); err != nil {
			return err
		}
		out.SearchHit = &part
	default:
		return fmt.Errorf("unknown prompt reference kind %q", tag.Kind)
	}
	if err := out.Validate(); err != nil {
		return err
	}
	*p = out
	return nil
}

// RewindMode selects which point in a turn a rewind restores to.
type RewindMode string

// RewindModeBeforeTurn restores state before the anchor ask.
const RewindModeBeforeTurn RewindMode = "before_turn"

// BlueprintTranscriptStatus is the lifecycle state of a blueprint transcript row.
type BlueprintTranscriptStatus string

const (
	BlueprintTranscriptStatusProposed         BlueprintTranscriptStatus = "proposed"
	BlueprintTranscriptStatusAwaitingApproval BlueprintTranscriptStatus = "awaiting_approval"
	BlueprintTranscriptStatusApproved         BlueprintTranscriptStatus = "approved"
	BlueprintTranscriptStatusRevised          BlueprintTranscriptStatus = "revised"
	BlueprintTranscriptStatusSuperseded       BlueprintTranscriptStatus = "superseded"
	BlueprintTranscriptStatusRejected         BlueprintTranscriptStatus = "rejected"
)

// BlueprintCardPhase mirrors Den inline-card phase chrome for a blueprint transcript row.
type BlueprintCardPhase string

const (
	BlueprintCardPhaseDrafting BlueprintCardPhase = "drafting"
	BlueprintCardPhaseReady    BlueprintCardPhase = "ready"
	BlueprintCardPhaseChanged  BlueprintCardPhase = "changed"
	BlueprintCardPhaseApproved BlueprintCardPhase = "approved"
	BlueprintCardPhaseBuilding BlueprintCardPhase = "building"
	// BlueprintCardPhaseRejected is the terminal record for a run that ended with the
	// blueprint still a draft. BlueprintTranscriptStatus says whether that was the
	// human answering no or the run being superseded.
	BlueprintCardPhaseRejected BlueprintCardPhase = "rejected"
	// BlueprintCardPhaseUnknown is a run on a phase that declares no role the
	// card can show.
	BlueprintCardPhaseUnknown BlueprintCardPhase = "unknown"
)

// PromptCacheTier names the stable boundary a prompt-cache breakpoint closes.
type PromptCacheTier string

const (
	// PromptCacheTierNone marks no boundary.
	PromptCacheTierNone PromptCacheTier = ""
	// PromptCacheTierStanding closes the standing prefix: the system prompt
	// and the tool schemas, which change only when the host re-decides them.
	PromptCacheTierStanding PromptCacheTier = "standing"
	// PromptCacheTierHistory closes stable history, which grows every call.
	PromptCacheTierHistory PromptCacheTier = "history"
)

// MaxMessageNavigationRefs bounds durable interaction metadata per message.
const MaxMessageNavigationRefs = 128

// NavigationStatus describes resolution, independently of citation grounding.
type NavigationStatus string

const (
	NavigationPending     NavigationStatus = "pending"
	NavigationResolved    NavigationStatus = "resolved"
	NavigationAmbiguous   NavigationStatus = "ambiguous"
	NavigationMissing     NavigationStatus = "missing"
	NavigationUnavailable NavigationStatus = "unavailable"
)

// NavigationUnavailableReason classifies why a worker-scoped navigation target is unavailable.
type NavigationUnavailableReason string

const (
	NavigationUnavailableReasonWorkspaceCleared  NavigationUnavailableReason = "workspace_cleared"
	NavigationUnavailableReasonWorkspaceGone     NavigationUnavailableReason = "workspace_gone"
	NavigationUnavailableReasonVolumeUnavailable NavigationUnavailableReason = "volume_unavailable"
)

// WorkerWorkspaceState classifies the lifecycle state of a worker's own copy of the project.
type WorkerWorkspaceState string

const (
	WorkerWorkspaceStatePreparing         WorkerWorkspaceState = "preparing"
	WorkerWorkspaceStateRecovering        WorkerWorkspaceState = "recovering"
	WorkerWorkspaceStateVolumeUnavailable WorkerWorkspaceState = "volume_unavailable"
	WorkerWorkspaceStateReady             WorkerWorkspaceState = "ready"
	WorkerWorkspaceStateNone              WorkerWorkspaceState = "none"
	WorkerWorkspaceStateCleared           WorkerWorkspaceState = "cleared"
	WorkerWorkspaceStateGone              WorkerWorkspaceState = "gone"
)

// WorkerWorkspaceChangeKind classifies a changed file inside a worker workspace.
type WorkerWorkspaceChangeKind string

const (
	WorkerWorkspaceChangeKindAdded   WorkerWorkspaceChangeKind = "added"
	WorkerWorkspaceChangeKindChanged WorkerWorkspaceChangeKind = "changed"
	WorkerWorkspaceChangeKindRenamed WorkerWorkspaceChangeKind = "renamed"
)

// SourceTreeSectionKind identifies one of the three static Files tree sections.
type SourceTreeSectionKind string

const (
	SourceTreeSectionKindProject SourceTreeSectionKind = "project"
	SourceTreeSectionKindOutside SourceTreeSectionKind = "outside"
	SourceTreeSectionKindWorkers SourceTreeSectionKind = "workers"
)

// MessageReferenceKind identifies a retrieval target.
type MessageReferenceKind string

const (
	MessageReferenceKindPathFile       MessageReferenceKind = "path_file"
	MessageReferenceKindPathFolder     MessageReferenceKind = "path_folder"
	MessageReferenceKindExternalFile   MessageReferenceKind = "external_file"
	MessageReferenceKindExternalFolder MessageReferenceKind = "external_folder"
	MessageReferenceKindSearchHit      MessageReferenceKind = "search_hit"
)

type Message struct {
	ID        string           `json:"id"`
	Role      MessageRole      `json:"role"`
	Content   string           `json:"content"`
	Origin    MessageOrigin    `json:"origin"`
	Authority ContentAuthority `json:"authority"`
	TrustTier ContentTrustTier `json:"trust_tier"`
	// AuthorPersonID names the person who wrote a prompt message.
	AuthorPersonID string `json:"author_person_id,omitempty"`
	// ContentParts preserves instruction and data boundaries.
	ContentParts []MessageContentPart `json:"content_parts,omitempty"`
	// HostSecretRedaction records host-replaced secret spans.
	HostSecretRedaction *HostSecretRedactionMeta `json:"host_secret_redaction,omitempty"`
	Kind                MessageKind              `json:"kind,omitempty"`
	HostSignalID        string                   `json:"host_signal_id,omitempty"`
	// WorkerID identifies the worker run associated with this row.
	WorkerID         string                `json:"worker_id,omitempty"`
	WorkflowRunID    string                `json:"workflow_run_id,omitempty"`
	WorkflowBoundary *WorkflowBoundaryMeta `json:"workflow_boundary,omitempty"`
	ProgressComplete *ProgressCompleteMeta `json:"progress_complete,omitempty"`
	ProgressUpdate   *ProgressUpdateMeta   `json:"progress_update,omitempty"`
	WorkflowFeedback *WorkflowFeedbackMeta `json:"workflow_feedback,omitempty"`
	WorkflowExplain  *WorkflowExplainMeta  `json:"workflow_explain,omitempty"`
	IndexWarming     *IndexWarmingMeta     `json:"index_warming,omitempty"`
	Blueprint        *BlueprintMeta        `json:"blueprint,omitempty"`
	CompletionReport *CompletionReportMeta `json:"completion_report,omitempty"`
	// An empty ToolCalls slice clears the client batch; nil preserves it.
	ToolCalls            []ToolCall            `json:"tool_calls,omitempty"`
	ToolResult           *ToolResult           `json:"tool_result,omitempty"`
	WorkerSummary        *WorkerSummaryMeta    `json:"worker_summary,omitempty"`
	Grounding            *CitationGrounding    `json:"grounding,omitempty"`
	NavigationRefs       []NavigationReference `json:"navigation_refs,omitempty"`
	SourceContext        *SourceContext        `json:"source_context,omitempty"`
	CompactedChunk       *CompactedChunkMeta   `json:"compacted_chunk,omitempty"`
	CompactionCheckpoint bool                  `json:"compaction_checkpoint,omitempty"`
	Visibility           MessageVisibility     `json:"visibility,omitempty"`
	// PromptCacheBreakpoint marks a stable boundary a provider may cache up
	// to, and which tier it closes.
	PromptCacheBreakpoint PromptCacheTier `json:"prompt_cache_breakpoint,omitempty"`
	// ContextPinned protects session identity rows during prompt fitting.
	ContextPinned bool `json:"context_pinned,omitempty"`
	// Seq is the durable transcript mutation clock.
	Seq int64 `json:"seq,omitempty"`
	// ArtifactIDs references visual artifacts for coordinator "present" projection.
	ArtifactIDs []string `json:"artifact_ids,omitempty"`
	// EvidenceHandles lists handles minted with this tool result.
	EvidenceHandles []string `json:"evidence_handles,omitempty"`
	// Diet is an optional host strategy override stamped at commit.
	Diet *MessageDiet `json:"diet,omitempty"`
	// NoteCarrierID names the assistant message an agent note reads above.
	NoteCarrierID string `json:"note_carrier_id,omitempty"`
	// Ord is the immutable per-session creation ordinal.
	Ord               int64       `json:"ord,omitempty"`
	DraftVersionCount int         `json:"draft_version_count,omitempty"`
	DraftStatus       DraftStatus `json:"draft_status,omitempty"`
	// Status is the runtime-derived message state.
	Status MessageLiveStatus `json:"status,omitempty"`
	// ComposingTokens is transient and never includes generated program text.
	ComposingTokens int `json:"composing_tokens,omitempty"`
	// GeneratingTokens estimates tokens for the active stream.
	GeneratingTokens int       `json:"generating_tokens,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	// RequestAssembly holds transient prompt-assembly state outside HTTP and SSE.
	RequestAssembly requestframe.State `json:"-"`
	// ModelReasoning holds provider-specific replay state outside HTTP and SSE.
	ModelReasoning *ModelReasoning `json:"-"`
	// ShownEnds lists the finished work whose end this message shows.
	// Storing the message closes what the session is owed for those that its
	// text still shows.
	ShownEnds []ShownEnd `json:"-"`
	// Loss says how much of the result's text this message lacks.
	Loss ResultLoss `json:"-"`
}

// ResultLoss says how much of a result's text the model does not get. A later
// step can only add to it.
type ResultLoss int

const (
	// ResultWhole lacks nothing.
	ResultWhole ResultLoss = iota
	// ResultCut lacks a part that did not fit.
	ResultCut
	// ResultWithheld gives a refusal in place of the text.
	ResultWithheld
)

// ShownEnd names one piece of finished work by its kind and its own id.
type ShownEnd struct {
	Kind     string `json:"kind"`
	SourceID string `json:"source_id"`
	// Stays says that the message still shows the end once it is shortened.
	Stays bool `json:"-"`
}

// ModelReasoning stores provider-specific replay state for one assistant turn.
type ModelReasoning struct {
	ProviderID string `json:"provider_id,omitempty"`
	Model      string `json:"model,omitempty"`
	// Text is the flattened plaintext trace.
	Text string `json:"text,omitempty"`
	// Details preserves structured reasoning blocks byte-for-byte.
	Details []json.RawMessage `json:"details,omitempty"`
}

// RedactionKind is what one replacement claims.
type RedactionKind string

const (
	// RedactionKindSecret marks a detected secret that was removed.
	RedactionKindSecret RedactionKind = "secret"
	// RedactionKindManagedReference marks a protected value written as its
	// capability reference. The source still holds the value.
	RedactionKindManagedReference RedactionKind = "managed_reference"
	// RedactionKindObserverMask marks content a standing policy never shows to
	// observers. Nothing was detected, and nothing is claimed about the value.
	RedactionKindObserverMask RedactionKind = "observer_mask"
)

// RedactionSource is the evidence lens that justified one replacement.
type RedactionSource string

const (
	RedactionSourceShapeRule        RedactionSource = "shape_rule"
	RedactionSourceContainerHarvest RedactionSource = "container_harvest"
	RedactionSourceRememberedMatch  RedactionSource = "remembered_match"
	// RedactionSourcePolicy marks host-declared observer masks.
	RedactionSourcePolicy RedactionSource = "policy"
)

// Occurrences is the number of replacements in this copy.
func (m *HostSecretRedactionMeta) Occurrences() int {
	if m == nil {
		return 0
	}
	return len(m.Spans)
}

// References is the number of protected values written as their reference.
func (m *HostSecretRedactionMeta) References() int {
	references := 0
	for _, span := range m.SpanList() {
		if span.Kind == RedactionKindManagedReference {
			references++
		}
	}
	return references
}

// Redactions is the number of replacements that are not references: removed
// secrets and observer masks.
func (m *HostSecretRedactionMeta) Redactions() int {
	return m.Occurrences() - m.References()
}

// SpanList is the replacements in this copy, empty when nothing was replaced.
func (m *HostSecretRedactionMeta) SpanList() []RedactedSpan {
	if m == nil {
		return nil
	}
	return m.Spans
}

// NewHostSecretRedactionMeta states the provenance of one screened copy,
// returning nil when nothing was replaced so presence stays authoritative.
func NewHostSecretRedactionMeta(spans []RedactedSpan) *HostSecretRedactionMeta {
	if len(spans) == 0 {
		return nil
	}
	return &HostSecretRedactionMeta{Spans: spans}
}

// DefaultTranscriptPageLimit is the page size when GET .../messages omits
// limit; Den mirrors the value.
const DefaultTranscriptPageLimit = 100

// MaxTranscriptPageLimit caps a client-supplied limit.
const MaxTranscriptPageLimit = 500

// TranscriptPageQuery selects a transcript window by exclusive ordinal bound.
type TranscriptPageQuery struct {
	Limit    int    `json:"limit"`
	Before   *int64 `json:"before,omitempty"`
	After    *int64 `json:"after,omitempty"`
	WorkerID string `json:"worker_id,omitempty"`
}

// EffectiveLimit returns the clamped page size.
func (q TranscriptPageQuery) EffectiveLimit() int {
	if q.Limit <= 0 {
		return DefaultTranscriptPageLimit
	}
	if q.Limit > MaxTranscriptPageLimit {
		return MaxTranscriptPageLimit
	}
	return q.Limit
}

// CitationVerdict is the three-tier host resolution outcome on citation wire fields.
type CitationVerdict string

const (
	CitationVerdictMatched      CitationVerdict = "matched"
	CitationVerdictTraced       CitationVerdict = "traced"
	CitationVerdictUnverifiable CitationVerdict = "unverifiable"
)

// CitationGroundingCheckStatus is the host-authored semantic outcome of a grounding check.
type CitationGroundingCheckStatus string

const (
	CitationGroundingCheckStatusPassed   CitationGroundingCheckStatus = "passed"
	CitationGroundingCheckStatusFailed   CitationGroundingCheckStatus = "failed"
	CitationGroundingCheckStatusAdvisory CitationGroundingCheckStatus = "advisory"
)

// CitationGroundingCheckKind classifies a grounding check for UI grouping.
const (
	CitationGroundingCheckKindCitation  = "citation"
	CitationGroundingCheckKindLifecycle = "lifecycle"
)

// SpawnChildRequest creates an isolated worker child session.
type SpawnChildRequest struct {
	AgentType string   `json:"agent_type"`
	Prompt    string   `json:"prompt"`
	Files     []string `json:"files,omitempty"`
	// WorkerJobID is the job that asks for the chat. Asking again for the same job finds the same chat.
	WorkerJobID string `json:"-"`
	// Copied says that Prompt holds text the coordinator copied rather than wrote.
	Copied bool `json:"-"`
}

type ToolResultUiVisibility string

const (
	ToolResultUiVisibilityNormal ToolResultUiVisibility = "normal"
	ToolResultUiVisibilityBenign ToolResultUiVisibility = "benign"
)

// Failure classes say whose fault an invocation outcome was.
const (
	// FailureClassOwnerError reports failure during subsystem execution.
	FailureClassOwnerError = "owner_error"
	// FailureClassHostRejection is a host rule declining a call as formed.
	FailureClassHostRejection = "host_rejection"
	// FailureClassPolicyRejection is a policy unit declining a call as formed.
	FailureClassPolicyRejection = "policy_rejection"
	// FailureClassContentPolicyRejection is a content rule declining a call.
	FailureClassContentPolicyRejection = "content_policy_rejection"
	// FailureClassIsolationRejection is a typed generic-boundary stop. The
	// selected operation owner remains unchanged and may not have been invoked.
	FailureClassIsolationRejection = "isolation_rejection"
	// FailureClassHostFault is the host failing to record an outcome its
	// caller stated; neither the caller nor the subsystem owner caused it.
	FailureClassHostFault = "host_fault"
)

// failureClassCallerFault declares, for each failure class, whether the
// outcome describes something the caller did. Only caller faults belong in
// repetition accounting.
var failureClassCallerFault = map[string]bool{
	FailureClassOwnerError:             false,
	FailureClassHostRejection:          true,
	FailureClassPolicyRejection:        true,
	FailureClassContentPolicyRejection: true,
	FailureClassIsolationRejection:     true,
	FailureClassHostFault:              false,
}

// CallerFault reports whether this outcome describes something the caller did.
// An outcome with no failure recorded is a plain rejection and counts; so does
// a class nothing declares, since repetition accounting must not miss it.
func (f *InvocationFailure) CallerFault() bool {
	if f == nil {
		return true
	}
	fault, declared := failureClassCallerFault[f.Class]
	return fault || !declared
}

// VisualArtifactSource names the producer of a VisualArtifact.
type VisualArtifactSource string

const (
	VisualArtifactSourceRender    VisualArtifactSource = "render"
	VisualArtifactSourceCapture   VisualArtifactSource = "capture"
	VisualArtifactSourceFetch     VisualArtifactSource = "fetch"
	VisualArtifactSourceUser      VisualArtifactSource = "user"
	VisualArtifactSourceWorkspace VisualArtifactSource = "workspace"
)

// Valid reports whether s is a defined VisualArtifactSource wire value.
func (s VisualArtifactSource) Valid() bool {
	switch s {
	case VisualArtifactSourceRender, VisualArtifactSourceCapture, VisualArtifactSourceFetch, VisualArtifactSourceUser, VisualArtifactSourceWorkspace:
		return true
	default:
		return false
	}
}

// PresentableStillVisualMime reports whether closeout may present the artifact.
func PresentableStillVisualMime(mime string) bool {
	mime = strings.TrimSpace(mime)
	if mime == "" {
		return false
	}
	lower := strings.ToLower(mime)
	if strings.HasPrefix(lower, "video/") {
		return false
	}
	if strings.EqualFold(mime, "application/vnd.lycaon.filmstrip+zip") {
		return true
	}
	return strings.HasPrefix(lower, "image/")
}

// PresentableStill reports whether this artifact should ride closeout artifact_ids.
func (v VisualArtifact) PresentableStill() bool {
	return PresentableStillVisualMime(v.Mime)
}

// ArtifactReferenceKind names a durable claim on an artifact.
type ArtifactReferenceKind string

const (
	// ArtifactReferenceKindMessagePresent is a coordinator present row.
	ArtifactReferenceKindMessagePresent ArtifactReferenceKind = "message_present"
	// ArtifactReferenceKindMessageAttachment is a human attachment on a prompt.
	ArtifactReferenceKindMessageAttachment ArtifactReferenceKind = "message_attachment"
	// ArtifactReferenceKindToolResult is the visual a tool result carries.
	ArtifactReferenceKindToolResult ArtifactReferenceKind = "tool_result"
	// ArtifactReferenceKindProjectCover is the project's home-card cover.
	ArtifactReferenceKindProjectCover ArtifactReferenceKind = "project_cover"
)

// PrimaryCode is the first code raised against this result, or empty. Card
// selection and quiet chrome bind to one code; the rest stay addressable.
func (t *ToolResult) PrimaryCode() string {
	if t == nil || len(t.Codes) == 0 {
		return ""
	}
	return t.Codes[0]
}

// ChangedFiles reports whether the call created, changed, moved or removed a
// file or folder outside the chat's scratch folder.
func (t *ToolResult) ChangedFiles() bool {
	switch {
	case t == nil:
		return false
	case t.FilesChanged != nil:
		return *t.FilesChanged
	}
	return len(t.FileEdits) > 0 || t.FileEditsOmitted > 0
}

// MayHaveChangedFiles reports whether the call changed a file, or lost the
// record of whether it did.
func (t *ToolResult) MayHaveChangedFiles() bool {
	return t.ChangedFiles() || t != nil && t.FilesChangedUnknown
}

// AddWorkerStarts adds the workers that known does not name yet.
func AddWorkerStarts(known []WorkerDispatch, more ...WorkerDispatch) []WorkerDispatch {
	out := slices.Clone(known)
	for _, started := range more {
		if !slices.ContainsFunc(out, func(have WorkerDispatch) bool { return have.WorkerID == started.WorkerID }) {
			out = append(out, started)
		}
	}
	return out
}

// StartedWorkers lists the workers that the call gave a round.
func (t *ToolResult) StartedWorkers() []WorkerDispatch {
	if t == nil {
		return nil
	}
	started := slices.Clone(t.WorkerStarts)
	if t.Dispatch != nil {
		started = append(started, *t.Dispatch)
	}
	return slices.DeleteFunc(started, func(d WorkerDispatch) bool { return strings.TrimSpace(d.WorkerID) == "" })
}

// HasDurableEffect reports whether the result records an effect that
// outlives the call: a changed record, a worker dispatch, an overlay promotion, a recorded
// verdict, or file changes and their previews. Failed calls can still carry
// these. A field that records a new durable effect belongs here.
func (t *ToolResult) HasDurableEffect() bool {
	return t != nil && (t.Dispatch != nil ||
		len(t.RecordsChanged) > 0 ||
		t.OverlayPromotion != nil ||
		t.Verdict != nil ||
		t.ChangedFiles() || len(t.FileEdits) > 0 || t.FileEditsOmitted > 0 ||
		len(t.FileEditPreviews) > 0 ||
		len(t.PromotionPreviews) > 0)
}
