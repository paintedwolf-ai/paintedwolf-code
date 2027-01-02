// Code generated from docs/openapi.yaml. DO NOT EDIT.

package api

import "time"
import "github.com/lycaon/lycaon/pkg/literaljson"

// AbortSessionRequest
type AbortSessionRequest struct {
	// Optional note for worker cancellation envelopes
	Reason string `json:"reason,omitempty"`
}

// ActionContinuation
type ActionContinuation struct {
	BootID         string             `json:"boot_id,omitempty"`
	ContinuationID string             `json:"continuation_id"`
	SessionID      string             `json:"session_id"`
	Action         ContinuationAction `json:"action"`
	State          ContinuationState  `json:"state"`
	Reason         ContinuationReason `json:"reason,omitempty"`
	TurnID         string             `json:"turn_id,omitempty"`
	FailureCode    string             `json:"failure_code,omitempty"`
	OpenedAt       time.Time          `json:"opened_at"`
	ResolvedAt     *time.Time         `json:"resolved_at,omitempty"`
}

// ActionDescriptor The host's account of one visible action, composed from typed facts on the call, its result or its command activity. Den draws every action card from this and owns only copy and formatting.
type ActionDescriptor struct {
	// Verb-first action name from the tool presentation catalog.
	Label string `json:"label"`
	// Optional one-line target shown muted on the row between the label and outcome.
	RowTarget string    `json:"row_target,omitempty"`
	Status    string    `json:"status"`
	Ran       ActionRan `json:"ran"`
	// At most four facts, in vocabulary order, at most one of each kind.
	Facts []ActionFact `json:"facts"`
	// Fact kinds whose compact form makes the row's outcome text, in order.
	Row     []ActionFactKind `json:"row"`
	Preview *ActionPreview   `json:"preview,omitempty"`
	// What the host says about the result, apart from the result's own text in the preview.
	HostNote string `json:"host_note,omitempty"`
	// Records the action has, in the order Input, Output, Receipt; absent kinds are omitted.
	Links  []ActionLink  `json:"links"`
	Opener *ActionOpener `json:"opener,omitempty"`
	// Actions sharing a key render as one card: one terminal session, one page session, repeated reads of one path, or a burst of one coordination family. Empty for an action that stands alone.
	FoldKey string `json:"fold_key,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ActionDescriptor) MarshalJSON() ([]byte, error) {
	type wire ActionDescriptor
	value := wire(v)
	if value.Facts == nil {
		value.Facts = []ActionFact{}
	}
	if value.Row == nil {
		value.Row = []ActionFactKind{}
	}
	if value.Links == nil {
		value.Links = []ActionLink{}
	}
	return literaljson.Marshal(value)
}

// ActionFact One typed fact. The fields a kind uses are listed on each field; Den formats the values and owns the label for each kind.
type ActionFact struct {
	Kind ActionFactKind `json:"kind"`
	// source_observation: gaps in a command's before-and-after comparison.
	SourceCoverage []CommandFolderCoverage `json:"source_coverage,omitempty"`
	// source_observation: windows still settling when the result was published.
	SourceWindows []string `json:"source_windows,omitempty"`
	// result: how the action ended.
	Outcome ActionResultOutcome `json:"outcome,omitempty"`
	// result: process exit status.
	ExitCode *int `json:"exit_code,omitempty"`
	// result: HTTP response status.
	HTTPStatus *int `json:"http_status,omitempty"`
	// result: a short identifier the outcome produced, such as a commit.
	Ref string `json:"ref,omitempty"`
	// changed: files touched. found: files the matches are in.
	Files int `json:"files,omitempty"`
	// changed: lines added.
	Added int `json:"added,omitempty"`
	// changed: lines removed.
	Removed int `json:"removed,omitempty"`
	// changed: hunks.
	Hunks int `json:"hunks,omitempty"`
	// changed: new files.
	Created int `json:"created,omitempty"`
	// found: how many. steps: how many members.
	Count int `json:"count,omitempty"`
	// found: what was counted.
	Noun string `json:"noun,omitempty"`
	// found: up to three named items, such as loaded tools.
	Items []string `json:"items,omitempty"`
	// found: high-severity findings.
	High int `json:"high,omitempty"`
	// found: medium-severity findings.
	Medium int `json:"medium,omitempty"`
	// found: low-severity findings.
	Low int `json:"low,omitempty"`
	// took: elapsed time of a settled action.
	DurationMs int64 `json:"duration_ms,omitempty"`
	// steps: members that failed, were refused or were interrupted.
	Failed int `json:"failed,omitempty"`
	// steps: what a member is.
	Unit string `json:"unit,omitempty"`
	// steps: the members' actions in order, for a session such as a terminal.
	Sequence []string `json:"sequence,omitempty"`
	// stopped_by: what stopped or approved the action. loaded_by: how a tool or skill was resolved.
	By string `json:"by,omitempty"`
	// stopped_by: the host stop or rejection code.
	Code string `json:"code,omitempty"`
	// stopped_by: who decided an approval.
	DecidedBy string `json:"decided_by,omitempty"`
	// stopped_by: when an approval was decided.
	DecidedAt *time.Time `json:"decided_at,omitempty"`
	// network: hosts reached.
	Hosts []string `json:"hosts,omitempty"`
	// network: how traffic left the host.
	Egress string `json:"egress,omitempty"`
	// worker: the worker's role.
	Role string `json:"role,omitempty"`
	// worker: the worker's state (started, queued, complete, partial, failed, canceled, held, open, needs_decision). process: the process state.
	State string `json:"state,omitempty"`
	// budget: amount used.
	Used int64 `json:"used,omitempty"`
	// budget: amount allowed.
	Limit int64 `json:"limit,omitempty"`
	// process: listening port.
	Port *int `json:"port,omitempty"`
	// captured: the artifact's caption.
	Caption string `json:"caption,omitempty"`
	// captured: the artifact.
	ArtifactID string `json:"artifact_id,omitempty"`
	// containment: the confinement mode.
	Mode string `json:"mode,omitempty"`
}

// ActionLink
type ActionLink struct {
	Kind       string                `json:"kind"`
	ContentRef *ChatContentReference `json:"content_ref,omitempty"`
	// output: a background process whose output is the record.
	ProcessHandle string `json:"process_handle,omitempty"`
	// receipt: the program activities the receipt document covers.
	Receipts []ActionReceiptScope `json:"receipts,omitempty"`
}

// ActionOpener Where the action's subject opens, beyond its records.
type ActionOpener struct {
	Kind string `json:"kind"`
	// file: the path, as the action named it.
	Path string `json:"path,omitempty"`
	// file: the line to open at.
	Line *int `json:"line,omitempty"`
	// search: what to search for.
	Query string `json:"query,omitempty"`
	// terminal: the session whose output opens.
	ProcessHandle string `json:"process_handle,omitempty"`
}

// ActionPreview
type ActionPreview struct {
	Kind  string              `json:"kind"`
	Lines []ActionPreviewLine `json:"lines,omitempty"`
	// Further lines not shown.
	LinesOmitted int `json:"lines_omitted,omitempty"`
	// output: the lines are the end of the stream.
	Tail bool `json:"tail,omitempty"`
	// output: the lines are in these activities' execution receipts, which Den reads when the card opens; head for a success, tail for a failure or a running activity.
	Receipts []ActionReceiptScope `json:"receipts,omitempty"`
	// image: the artifact to show.
	ArtifactID string `json:"artifact_id,omitempty"`
	// image: the artifact's caption.
	Caption string `json:"caption,omitempty"`
}

// ActionPreviewLine
type ActionPreviewLine struct {
	Text   string `json:"text"`
	Stream string `json:"stream,omitempty"`
	// diff: added or removed.
	Sign string `json:"sign,omitempty"`
	// hits: where the line is.
	Location string `json:"location,omitempty"`
	// steps: how the step ended.
	State string `json:"state,omitempty"`
}

// ActionRan
type ActionRan struct {
	// What the action ran or addressed, already screened for secrets.
	Text string `json:"text"`
	// What the text is, for the copy control's name.
	Noun      string                   `json:"noun"`
	Redaction *HostSecretRedactionMeta `json:"redaction,omitempty"`
}

// ActionReceiptScope
type ActionReceiptScope struct {
	ProgramID  string `json:"program_id"`
	ActivityID string `json:"activity_id"`
}

// ActiveWorkflowRunResponse
type ActiveWorkflowRunResponse struct {
	// The chat's active run; null when it has none.
	Run *WorkflowRun `json:"run"`
}

// ActivityEvent One session-scoped host activity lease. The active edge opens the lease and the done edge with the same activity_id closes it. Further active edges replace measured progress on that lease; arguments remain on the canonical transcript tool call. A lease outlives the turn that opened it: an awaiting_wake lease spans an idle session, so a client closes leases on their done edge or an authoritative session activity snapshot, never on a session status change.
type ActivityEvent struct {
	ActivityID string         `json:"activity_id"`
	SessionID  string         `json:"session_id"`
	Kind       ActivityKind   `json:"kind"`
	Status     ActivityStatus `json:"status"`
	StartedAt  time.Time      `json:"started_at"`
	// The running tool, or on awaiting_wake the tool call that parked the session (`wait`, or `command` whose program waits). Absent on a host-armed awaiting_wake lease.
	ToolName string `json:"tool_name,omitempty"`
	// The call tool_name names. On awaiting_wake it binds the lease to the parked call, whose result carries completion state parked.
	ToolCallID string        `json:"tool_call_id,omitempty"`
	Progress   *ToolProgress `json:"progress,omitempty"`
	// Subscriptions that will end an awaiting_wake lease, in the host's own vocabulary (timer, next_worker_done, process_done, …). Present only on awaiting_wake, and what the client names rather than inferring a subject from the sleep reason. A parked command's lease subscribes to program_done, which only the host arms.
	WaitTriggers []string `json:"wait_triggers,omitempty"`
	// Host delivery phase for an awaiting_wake lease.
	WaitDelivery WaitDeliveryState `json:"wait_delivery,omitempty"`
	// Exact handles selected by the host for this wait lease.
	WaitHandles []string `json:"wait_handles,omitempty"`
	// What asked the local decision engine. Present only on deciding, which the host opens only while an available engine is answering; the answer arrives as a turn_load event.
	DecisionTrigger TurnLoadTrigger `json:"decision_trigger,omitempty"`
	// Present only on indexing_credentials.
	Indexing *CredentialIndexingProgress `json:"indexing,omitempty"`
	// Turn identifier correlated with this activity lease, when known.
	TurnID string `json:"turn_id,omitempty"`
	// Turn attempt identifier correlated with this activity lease, when known.
	AttemptID string `json:"attempt_id,omitempty"`
	// Model or utility call identifier correlated with this activity lease, when known.
	CallID string `json:"call_id,omitempty"`
	// Call role that opened or joined this activity lease.
	Role ActivityCallRole `json:"role"`
	// Monotonic host-assigned sequence within epoch, in publication order across every lease, so clients can reject stale or out-of-order deliveries. When a new foreground attempt opens, the host closes the leases of earlier attempts before it.
	Seq int64 `json:"seq"`
	// Opaque host publisher instance identifier scoping seq across host restarts.
	Epoch string `json:"epoch"`
	// Closed local preparation phase currently active before provider transport; stalled says whether it stopped progressing.
	LocalPhase ActivityLocalPhase `json:"local_phase,omitempty"`
	// True when a required local preparation child crossed the no-progress stall threshold.
	Stalled bool `json:"stalled,omitempty"`
}

// AddSecretIgnoreRequest
type AddSecretIgnoreRequest struct {
	RootID string            `json:"root_id"`
	Entry  SecretIgnoreEntry `json:"entry"`
}

// AdvanceWorkflowRunRequest
type AdvanceWorkflowRunRequest struct {
	ExpectedRevision int64 `json:"expected_revision"`
}

// AdvisoryCVSS
type AdvisoryCVSS struct {
	Type   string   `json:"type"`
	Vector string   `json:"vector"`
	Score  *float64 `json:"score,omitempty"`
}

// AdvisoryPackageRef
type AdvisoryPackageRef struct {
	Name      string `json:"name,omitempty"`
	Version   string `json:"version,omitempty"`
	Ecosystem string `json:"ecosystem,omitempty"`
}

// AdvisoryRef One vulnerability under every id it is published as. osv_id is the canonical id chosen from the whole alias set (a CVE when one is known, else a GHSA, else the first ecosystem database id); the family lists carry every id, canonical included.
type AdvisoryRef struct {
	OSVID   string       `json:"osv_id,omitempty"`
	Kind    AdvisoryKind `json:"kind,omitempty"`
	CVEIDs  []string     `json:"cve_ids,omitempty"`
	GHSAIDs []string     `json:"ghsa_ids,omitempty"`
	// Ecosystem advisory database ids for the same vulnerability (GO-, PYSEC-, RUSTSEC-, MAL-, ...).
	Aliases        []string            `json:"aliases,omitempty"`
	Package        *AdvisoryPackageRef `json:"package,omitempty"`
	SeveritySource string              `json:"severity_source,omitempty"`
	CVSS           []AdvisoryCVSS      `json:"cvss,omitempty"`
	FixedVersions  []string            `json:"fixed_versions,omitempty"`
	URLs           []string            `json:"urls,omitempty"`
}

// AgentActivity A running tool call with one file target, from call start until its result commits.
type AgentActivity struct {
	ToolCallID string `json:"tool_call_id"`
	// Worker job that made the call; omitted for the chat itself.
	WorkerID string `json:"worker_id,omitempty"`
	Tool     string `json:"tool"`
	RootID   string `json:"root_id"`
	// Root-relative path.
	Path string `json:"path"`
	// Source branch identity of the checkout this activity targets; empty or omitted for the project folder trunk.
	BranchID string            `json:"branch_id,omitempty"`
	Kind     AgentActivityKind `json:"kind"`
}

// AgentContextInstruction
type AgentContextInstruction struct {
	// Root-relative AGENTS.md path in runtime precedence order.
	Path string `json:"path"`
}

// AgentContextSkill
type AgentContextSkill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Root-relative SKILL.md path.
	Path string `json:"path"`
}

// AgentIntent A write-family tool call whose mutation the host has resolved but not yet landed. Ranges are the resolved targets in the current document.
type AgentIntent struct {
	ID string `json:"id"`
	// Worker job that made the call; omitted for the chat itself.
	WorkerID   string               `json:"worker_id,omitempty"`
	ToolCallID string               `json:"tool_call_id"`
	Tool       string               `json:"tool"`
	Operation  AgentIntentOperation `json:"operation"`
	State      AgentIntentState     `json:"state"`
	// Approval checkpoint holding the mutation; present only while awaiting approval.
	CheckpointID string `json:"checkpoint_id,omitempty"`
	RootID       string `json:"root_id"`
	// Root-relative target path.
	Path string `json:"path"`
	// Source branch identity of the checkout this intent targets; empty or omitted for the project folder trunk.
	BranchID string `json:"branch_id,omitempty"`
	// Root-relative destination for move and copy.
	ToPath     string              `json:"to_path,omitempty"`
	DocumentID string              `json:"document_id,omitempty"`
	Epoch      int64               `json:"epoch,omitempty"`
	Extent     AgentPresenceExtent `json:"extent"`
	Ranges     []AgentTextRange    `json:"ranges"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v AgentIntent) MarshalJSON() ([]byte, error) {
	type wire AgentIntent
	value := wire(v)
	if value.Ranges == nil {
		value.Ranges = []AgentTextRange{}
	}
	return literaljson.Marshal(value)
}

// AgentPresenceEvent One session's complete presence, replacing any earlier value for that session.
type AgentPresenceEvent struct {
	ProjectID string               `json:"project_id"`
	SessionID string               `json:"session_id"`
	Revision  int64                `json:"revision"`
	Presence  AgentSessionPresence `json:"presence"`
}

// AgentPresenceSnapshot The host's ephemeral view of agent sessions in a project's files. It is held in memory, bounded per session, and empty after the host restarts.
type AgentPresenceSnapshot struct {
	ProjectID string `json:"project_id"`
	// Project presence revision; events with a revision at or below it are already reflected.
	Revision int64                  `json:"revision"`
	Sessions []AgentSessionPresence `json:"sessions"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v AgentPresenceSnapshot) MarshalJSON() ([]byte, error) {
	type wire AgentPresenceSnapshot
	value := wire(v)
	if value.Sessions == nil {
		value.Sessions = []AgentSessionPresence{}
	}
	return literaljson.Marshal(value)
}

// AgentRead Text a read-family tool call returned to the model in this turn, after host output limits. Output that spilled to a preview records no ranges.
type AgentRead struct {
	ID string `json:"id"`
	// Worker job that made the read; omitted for the chat itself.
	WorkerID string `json:"worker_id,omitempty"`
	// Order within the session's turn; higher is newer.
	Sequence   int64  `json:"sequence"`
	ToolCallID string `json:"tool_call_id"`
	Tool       string `json:"tool"`
	RootID     string `json:"root_id"`
	// Root-relative path.
	Path string `json:"path"`
	// Source branch identity of the checkout this read came from; empty or omitted for the project folder trunk.
	BranchID string `json:"branch_id,omitempty"`
	// Editor document the text came from; omitted when no document served the read.
	DocumentID string `json:"document_id,omitempty"`
	// Document epoch the anchors belong to.
	Epoch int64 `json:"epoch,omitempty"`
	// Document revision the model read.
	Revision int64               `json:"revision,omitempty"`
	Extent   AgentPresenceExtent `json:"extent"`
	Ranges   []AgentTextRange    `json:"ranges"`
	// True when text inside a range changed after the read by someone other than this session.
	Stale bool `json:"stale"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v AgentRead) MarshalJSON() ([]byte, error) {
	type wire AgentRead
	value := wire(v)
	if value.Ranges == nil {
		value.Ranges = []AgentTextRange{}
	}
	return literaljson.Marshal(value)
}

// AgentSessionPresence Everything one chat is doing in the project's files right now, including the workers it dispatched. A chat is its root session; worker child sessions fold into it and are identified per item by worker_id. Every list empty means the chat has no presence.
type AgentSessionPresence struct {
	// Root chat session.
	SessionID string `json:"session_id"`
	// Chat title; omitted until set.
	Title string `json:"title,omitempty"`
	// User-turn ordinal of the chat the activities, reads, and intents belong to.
	Turn         int                `json:"turn"`
	Activities   []AgentActivity    `json:"activities"`
	Reads        []AgentRead        `json:"reads"`
	Intents      []AgentIntent      `json:"intents"`
	WorkerDrafts []AgentWorkerDraft `json:"worker_drafts"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v AgentSessionPresence) MarshalJSON() ([]byte, error) {
	type wire AgentSessionPresence
	value := wire(v)
	if value.Activities == nil {
		value.Activities = []AgentActivity{}
	}
	if value.Reads == nil {
		value.Reads = []AgentRead{}
	}
	if value.Intents == nil {
		value.Intents = []AgentIntent{}
	}
	if value.WorkerDrafts == nil {
		value.WorkerDrafts = []AgentWorkerDraft{}
	}
	return literaljson.Marshal(value)
}

// AgentStandingDraft
type AgentStandingDraft struct {
	Name     string `json:"name"`
	Prompt   string `json:"prompt"`
	Replaces string `json:"replaces,omitempty"`
}

// AgentTextRange One span of a document. Lines are 1-based and inclusive and describe the document at the revision the item was recorded against. Characters are UTF-16 offsets within their line and appear only for search matches and for empty ranges where lines go in. Anchor and head are CRDT relative positions in the item's editor document epoch; clients resolve them in their replica so a span follows later edits, and fall back to lines only when the item has no document.
type AgentTextRange struct {
	StartLine      int    `json:"start_line"`
	EndLine        int    `json:"end_line"`
	StartCharacter *int   `json:"start_character,omitempty"`
	EndCharacter   *int   `json:"end_character,omitempty"`
	Anchor         []byte `json:"anchor,omitempty"`
	Head           []byte `json:"head,omitempty"`
}

// AgentWatch
type AgentWatch struct {
	WatchID             string                     `json:"watch_id"`
	Handle              string                     `json:"handle"`
	OwnerKind           string                     `json:"owner_kind"`
	ProjectID           string                     `json:"project_id"`
	SessionID           string                     `json:"session_id"`
	WorkerID            string                     `json:"worker_id,omitempty"`
	SourceProcessID     string                     `json:"source_process_id,omitempty"`
	Label               string                     `json:"label,omitempty"`
	Conditions          []WatchCondition           `json:"conditions"`
	ConditionSummary    string                     `json:"condition_summary"`
	Delivery            string                     `json:"delivery"`
	Repeat              bool                       `json:"repeat"`
	Derived             bool                       `json:"derived"`
	Keepable            bool                       `json:"keepable"`
	State               string                     `json:"state"`
	TerminalOutcome     string                     `json:"terminal_outcome,omitempty"`
	StandingDraft       *AgentStandingDraft        `json:"standing_draft,omitempty"`
	OverlappingStanding []OverlappingStandingWatch `json:"overlapping_standing,omitempty"`
	FinalReceipt        *AgentWatchReceipt         `json:"final_receipt,omitempty"`
	Revision            int                        `json:"revision"`
	ExpiresAt           time.Time                  `json:"expires_at"`
	CreatedAt           time.Time                  `json:"created_at"`
	UpdatedAt           time.Time                  `json:"updated_at"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v AgentWatch) MarshalJSON() ([]byte, error) {
	type wire AgentWatch
	value := wire(v)
	if value.Conditions == nil {
		value.Conditions = []WatchCondition{}
	}
	return literaljson.Marshal(value)
}

// AgentWatchListResponse
type AgentWatchListResponse struct {
	Watches []AgentWatch `json:"watches"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v AgentWatchListResponse) MarshalJSON() ([]byte, error) {
	type wire AgentWatchListResponse
	value := wire(v)
	if value.Watches == nil {
		value.Watches = []AgentWatch{}
	}
	return literaljson.Marshal(value)
}

// AgentWatchReceipt
type AgentWatchReceipt struct {
	Handle          string         `json:"handle"`
	State           string         `json:"state"`
	TerminalOutcome string         `json:"terminal_outcome,omitempty"`
	StandingWatchID string         `json:"standing_watch_id,omitempty"`
	MatchedKind     string         `json:"matched_kind,omitempty"`
	Occurrence      int64          `json:"occurrence,omitempty"`
	Detail          map[string]any `json:"detail,omitempty"`
	RecordedAt      time.Time      `json:"recorded_at,omitempty"`
}

// AgentWorkerDraft A worker job's pending change to one primary-tree file. Ranges are the changed lines of the current document and appear once the draft is ready.
type AgentWorkerDraft struct {
	WorkerID string                `json:"worker_id"`
	State    AgentWorkerDraftState `json:"state"`
	RootID   string                `json:"root_id"`
	// Root-relative path.
	Path string `json:"path"`
	// Source branch identity of the checkout this read came from; empty or omitted for the project folder trunk.
	BranchID   string              `json:"branch_id,omitempty"`
	DocumentID string              `json:"document_id,omitempty"`
	Epoch      int64               `json:"epoch,omitempty"`
	Insertions *int                `json:"insertions,omitempty"`
	Deletions  *int                `json:"deletions,omitempty"`
	Extent     AgentPresenceExtent `json:"extent"`
	Ranges     []AgentTextRange    `json:"ranges"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v AgentWorkerDraft) MarshalJSON() ([]byte, error) {
	type wire AgentWorkerDraft
	value := wire(v)
	if value.Ranges == nil {
		value.Ranges = []AgentTextRange{}
	}
	return literaljson.Marshal(value)
}

// ApprovalConfigResponse
type ApprovalConfigResponse struct {
	Scope      SettingsScope  `json:"scope"`
	Rules      []ApprovalRule `json:"rules"`
	MergedFrom []string       `json:"merged_from"`
	// Read-only effective approval rules contributed by extension packs. Project entries are additive and can never replace device entries.
	ManagedRules []ManagedApprovalRule `json:"managed_rules"`
	// Effective ask-line (light|balanced|strict), after project overlay merge.
	ApprovalPosture string `json:"approval_posture"`
	// Effective AI rationale toggle after merge. Default true.
	AIRationaleEnabled bool `json:"ai_rationale_enabled"`
	// Effective never-ask override after merge. True means the approval layer is disabled outright — no discretionary, substrate, secret-screen, or detection asks. Global-only: a project overlay may restore asking but can never set this true. Default false.
	NeverAsk bool `json:"never_ask"`
	// Present on project scope. default = inherit Settings; override = project set.
	FieldSources *ApprovalFieldSources `json:"field_sources,omitempty"`
	// Present on project scope. Device-global effective values for the following-Settings summary when the project override is disabled.
	Defaults *ApprovalDefaults `json:"defaults,omitempty"`
	// Present on project scope. Parts of the project's approvals.yaml the host did not apply. Repository policy can only tighten, so an unreadable file or posture applies as strict with approvals on, and the project's settings cannot be saved until the file is fixed.
	Rejected []ApprovalOverlayRejectedRow `json:"rejected,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ApprovalConfigResponse) MarshalJSON() ([]byte, error) {
	type wire ApprovalConfigResponse
	value := wire(v)
	if value.Rules == nil {
		value.Rules = []ApprovalRule{}
	}
	if value.MergedFrom == nil {
		value.MergedFrom = []string{}
	}
	if value.ManagedRules == nil {
		value.ManagedRules = []ManagedApprovalRule{}
	}
	return literaljson.Marshal(value)
}

// ApprovalDefaults
type ApprovalDefaults struct {
	ApprovalPosture    string `json:"approval_posture"`
	AIRationaleEnabled bool   `json:"ai_rationale_enabled"`
	// Device-global disable state before a project restoration override.
	NeverAsk bool `json:"never_ask"`
}

// ApprovalFieldSources
type ApprovalFieldSources struct {
	ApprovalPosture    string `json:"approval_posture"`
	AIRationaleEnabled string `json:"ai_rationale_enabled"`
	NeverAsk           string `json:"never_ask"`
}

// ApprovalFileChange
type ApprovalFileChange struct {
	// File surface being changed; index identifies a Git staging change.
	Target    string `json:"target,omitempty"`
	Path      string `json:"path"`
	RootID    string `json:"root_id,omitempty"`
	FromPath  string `json:"from_path,omitempty"`
	Operation string `json:"operation"`
	// Screened presentation text of the file before the change. Paths and text pass the host's capture screen; the hashes and sizes identify the exact bytes the reviewed action binds.
	Before string `json:"before"`
	// Screened presentation text of the file after the change.
	After        string `json:"after"`
	BeforeSHA256 string `json:"before_sha256,omitempty"`
	AfterSHA256  string `json:"after_sha256,omitempty"`
	BeforeBytes  int64  `json:"before_bytes"`
	AfterBytes   int64  `json:"after_bytes"`
	// Explains binary, oversized, or metadata-only previews.
	PreviewNote string `json:"preview_note,omitempty"`
}

// ApprovalGrant One revocable host-minted approval lease. Listed by GET /v1/approval-grants and removed by POST /v1/approval-grants/revoke. Each grant carries its typed subject (the same ApprovalSubject union as checkpoint plans) in place of per-kind fields.
type ApprovalGrant struct {
	// Host-classified elevated authority; empty for ordinary approvals.
	ElevatedEffects []ElevatedAccessEffect `json:"elevated_effects,omitempty"`
	// Opaque id bound to the complete authority and security witness.
	ID    string             `json:"id"`
	Scope ApprovalGrantScope `json:"scope"`
	// Host-classified enforcement reach of the lease across chats and projects. Filter, scope label, and device-scope note read only this field.
	Reach    ApprovalGrantReach    `json:"reach"`
	Category ApprovalGrantCategory `json:"category"`
	// Canonical grant subject rendered by kind (same ApprovalSubject shape as checkpoint plans). Secret fingerprints and exact-action digests stay host-only and never cross the wire.
	Subject ApprovalSubject `json:"subject"`
	// Host-rendered bounded-lease label.
	Title string `json:"title"`
	// When the host minted the lease.
	GrantedAt time.Time  `json:"granted_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// Reviewed host copy describing exactly what the lease covers.
	Coverage    string `json:"coverage"`
	ExpiresWhen string `json:"expires_when"`
	ReaskWhen   string `json:"reask_when"`
	// Canonical identity of the project a project-scoped lease binds to. Grants group by this, not by folder: attaching, detaching or moving a project's folders never moves or invalidates its saved approvals.
	ProjectID string `json:"project_id,omitempty"`
	// A folder the lease was granted from, for display only. Absent for a project with no folders attached.
	ProjectDir string `json:"project_dir,omitempty"`
	// True when the granted target no longer exists on this host — a path grant whose path fails Lstat, or a socket_path whose approved path no longer resolves to a usable socket, or whose retained binding is unavailable after replacement or engine restart. Saved intent is preserved until renewed or revoked.
	Unavailable bool `json:"unavailable,omitempty"`
	// True when re-resolution succeeds but the target differs from the stored resolved_path (grant is not applied until renewed).
	Repointed bool `json:"repointed,omitempty"`
	// True when expires_at is in the past (display; list may still return it briefly).
	Expired            bool                      `json:"expired,omitempty"`
	EffectiveAuthority SocketCapabilityAuthority `json:"effective_authority,omitempty"`
	// Host copy stating the service runs outside the sandbox and may act on files, processes, devices, and network.
	AuthorityWarning string `json:"authority_warning,omitempty"`
	// Origin of the lease (settings, checkpoint, recovery, attachment).
	Source string `json:"source,omitempty"`
	// The chat's root session id when scope is chat.
	ChatSessionID string `json:"chat_session_id,omitempty"`
	// Chat title on chat-scoped rows, for grouping in Settings.
	SessionTitle string `json:"session_title,omitempty"`
	// Host copy for revoke consequences. Socket grants use "Applies to the next local-service operation. Already-running processes and admitted requests retain access."
	RevokeAppliesTo string `json:"revoke_applies_to,omitempty"`
}

// ApprovalGrantRevokeResult
type ApprovalGrantRevokeResult struct {
	ID string `json:"id"`
	// True only when a grant with this id existed and was removed.
	Revoked bool         `json:"revoked"`
	Code    ApiErrorCode `json:"code,omitempty"`
	// Host copy when not revoked; absent on success. Branch on code.
	Message string `json:"message,omitempty"`
}

// ApprovalGrantsResponse
type ApprovalGrantsResponse struct {
	Grants []ApprovalGrant `json:"grants"`
	// Live ask quiets for the listed chats (suppression, not authority).
	Quiets map[string]AskQuiet `json:"quiets,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ApprovalGrantsResponse) MarshalJSON() ([]byte, error) {
	type wire ApprovalGrantsResponse
	value := wire(v)
	if value.Grants == nil {
		value.Grants = []ApprovalGrant{}
	}
	return literaljson.Marshal(value)
}

// ApprovalHeldRelease Values a person stored that an approving option would hand to the listed recipients. They leave only while the person's chat is unlocked: while it is locked, every option whose decision_action is approve needs the person's verified presence on this device, which also unlocks the chat, and the API bearer alone cannot answer it. A redacted send hands over nothing and needs none.
type ApprovalHeldRelease struct {
	// The chat whose unlock these values leave under.
	ChatSessionID string `json:"chat_session_id"`
	// The recipients are already approved; the card exists to unlock the chat, and its one option needs presence.
	UnlockOnly bool                      `json:"unlock_only,omitempty"`
	Secrets    []ApprovalHeldSecret      `json:"secrets"`
	Recipients []ApprovalSecretRecipient `json:"recipients"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ApprovalHeldRelease) MarshalJSON() ([]byte, error) {
	type wire ApprovalHeldRelease
	value := wire(v)
	if value.Secrets == nil {
		value.Secrets = []ApprovalHeldSecret{}
	}
	if value.Recipients == nil {
		value.Recipients = []ApprovalSecretRecipient{}
	}
	return literaljson.Marshal(value)
}

// ApprovalHeldSecret One value a person stored that this approval would send.
type ApprovalHeldSecret struct {
	Reference string `json:"reference"`
	Name      string `json:"name"`
	Version   int64  `json:"version"`
}

// ApprovalOption
type ApprovalOption struct {
	ID    string             `json:"id"`
	Kind  ApprovalOptionKind `json:"kind"`
	Rung  ApprovalOptionRung `json:"rung"`
	Scope ApprovalGrantScope `json:"scope,omitempty"`
	// Optional ladder heading when a card carries a second subject (absorbed predicate or host resources). Absent means the primary ladder.
	Group          string                 `json:"group,omitempty"`
	Title          string                 `json:"title"`
	Coverage       string                 `json:"coverage"`
	ExpiresWhen    string                 `json:"expires_when"`
	ReaskWhen      string                 `json:"reask_when"`
	DecisionAction ApprovalOptionDecision `json:"decision_action"`
	// When true, the option stays in its ladder slot but is not selectable. A slot that vanished would move every rung below it, so an unreachable rung is disabled in place and carries a note.
	Disabled bool `json:"disabled,omitempty"`
	// Host copy saying why a disabled option cannot be picked here. Present exactly when disabled is true.
	Note string `json:"note,omitempty"`
}

// ApprovalOverlayRejectedRow
type ApprovalOverlayRejectedRow struct {
	// The refused part, such as approval_posture, rules[2], grants, or never_ask. Absent when the whole file was refused.
	Entry string `json:"entry,omitempty"`
	// Why the part was not applied, from the vocabulary shared with detection-pack and scanner overlays. project_unreadable means none of the file applied; project_fields_forbidden means the part would have granted or loosened; invalid_entry means it was malformed. Clients branch on this rather than on detail.
	Code string `json:"code"`
	// What was wrong, for display beside the part.
	Detail string `json:"detail"`
}

// ApprovalPathSubject
type ApprovalPathSubject struct {
	// The agent's spelling when it differs from the canonical path.
	Requested string `json:"requested,omitempty"`
	// Canonical requested path.
	Path   string             `json:"path"`
	Access ApprovalPathAccess `json:"access"`
	// True when the request names a folder; false or omitted for a file.
	Folder bool `json:"folder,omitempty"`
	// True for key material or credential store paths that cannot widen beyond rung 0.
	Exact bool `json:"exact,omitempty"`
	// Missing canonical paths that approving creates, shallowest first.
	Create []string `json:"create,omitempty"`
}

// ApprovalPlan
type ApprovalPlan struct {
	// Canonical filesystem subjects for a path_access card; the approval selects one rung per subject.
	PathSubjects []ApprovalPathSubject    `json:"path_subjects,omitempty"`
	ID           string                   `json:"id"`
	ActionDigest string                   `json:"action_digest"`
	Stage        ApprovalPlanStage        `json:"stage"`
	Subject      ApprovalSubject          `json:"subject"`
	Presentation ApprovalPlanPresentation `json:"presentation"`
	// Every gate that fired, in citation-priority order. The first is the primary reason and is repeated in presentation.gate.
	Reasons []ApprovalGate   `json:"reasons"`
	Options []ApprovalOption `json:"options"`
	// Host-classified elevated access that a selectable saved option on this card can install. Empty when no choice would make the composer unlock indicator appear. Allow once is excluded.
	ElevatedEffects []ElevatedAccessEffect `json:"elevated_effects,omitempty"`
	// Id of the face option. Exactly one; computed by the host from the subject kind and rung set. Clients must not invent a fallback. A disabled face stays in that slot; Enter does not select another send.
	RecommendedOptionID string               `json:"recommended_option_id"`
	HeldRelease         *ApprovalHeldRelease `json:"held_release,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ApprovalPlan) MarshalJSON() ([]byte, error) {
	type wire ApprovalPlan
	value := wire(v)
	if value.Reasons == nil {
		value.Reasons = []ApprovalGate{}
	}
	if value.Options == nil {
		value.Options = []ApprovalOption{}
	}
	return literaljson.Marshal(value)
}

// ApprovalPlanPresentation
type ApprovalPlanPresentation struct {
	// Ephemeral review handle for one unprotected value. Does not authorize release or contain secret bytes.
	IgnoreCandidateID string               `json:"ignore_candidate_id,omitempty"`
	FileChanges       []ApprovalFileChange `json:"file_changes,omitempty"`
	Action            string               `json:"action"`
	Tool              string               `json:"tool,omitempty"`
	// Argv attributed to this card. When the subject is that same command (ordinary action approvals), it is the reviewed subject. When the subject is a write root, destination, socket, or secret, it is the causing command Den shows under the grant subject. Empty when no argv is known. Secret command cards carry a host-redacted argv here so From can name the send without leaking the match.
	Command   string                  `json:"command,omitempty"`
	Location  *ApprovalSecretLocation `json:"location,omitempty"`
	Impact    string                  `json:"impact"`
	Who       string                  `json:"who,omitempty"`
	IfWrong   string                  `json:"if_wrong,omitempty"`
	AllowLine string                  `json:"allow_line,omitempty"`
	// The one distinguishing fact the card leads with — first contact with this host, what the chat has already read — lifted by the host from the primary gate's citations. Absent when the gate cited no such fact.
	Lead string `json:"lead,omitempty"`
	// The primary reason this card exists. Other gates that fired on the same action are listed in the plan reasons.
	Gate ApprovalGate `json:"gate,omitempty"`
	// The facts that made the gates fire, grouped in gate-priority order. A card with a gate and no citations is invalid — the decision has to be able to show its work.
	Cited []PresentedFact `json:"cited,omitempty"`
	// Why the redacted send on this card is unavailable. The face stays Send redacted and is not selectable; clients render this as host copy beside the impact line and never infer unavailability themselves.
	OptionNote      string          `json:"option_note,omitempty"`
	GrantDelta      string          `json:"grant_delta,omitempty"`
	ConsequenceBand ConsequenceBand `json:"consequence_band,omitempty"`
	ConsequenceCode ConsequenceCode `json:"consequence_code,omitempty"`
	Detection       *DetectionMatch `json:"detection,omitempty"`
	// Extension approval-rule identities that governed this action.
	ApprovalRules []ApprovalRuleCitation `json:"approval_rules,omitempty"`
}

// ApprovalRecentAskRow
type ApprovalRecentAskRow struct {
	Gate ApprovalGate `json:"gate"`
	// Cards raised for this reason in the window.
	Asks    int `json:"asks"`
	Allowed int `json:"allowed"`
	// Denied, expired, or canceled.
	Denied    int        `json:"denied"`
	LastAskAt *time.Time `json:"last_ask_at,omitempty"`
	// Redaction-safe subject titles, most recent first.
	Subjects []string `json:"subjects,omitempty"`
	// When every subject in the row was a tunnel or request to hosts under one registrable site, the family pattern a Settings grant could lease. Absent otherwise.
	HostPattern string `json:"host_pattern,omitempty"`
}

// ApprovalRecentAsksResponse
type ApprovalRecentAsksResponse struct {
	WindowDays int                    `json:"window_days"`
	SinceAt    time.Time              `json:"since_at"`
	Asks       []ApprovalRecentAskRow `json:"asks"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ApprovalRecentAsksResponse) MarshalJSON() ([]byte, error) {
	type wire ApprovalRecentAsksResponse
	value := wire(v)
	if value.Asks == nil {
		value.Asks = []ApprovalRecentAskRow{}
	}
	return literaljson.Marshal(value)
}

// ApprovalRepeat
type ApprovalRepeat struct {
	ReasonKey string `json:"reason_key"`
	// Distinct subjects asked about under this reason.
	Count int `json:"count"`
	// Cards this reason has raised since the last user turn, this one included. Presentation only; nothing counts it to decide.
	Asks              int      `json:"asks,omitempty"`
	Subjects          []string `json:"subjects,omitempty"`
	SubjectsTruncated bool     `json:"subjects_truncated,omitempty"`
	SuppressedCount   int      `json:"suppressed_count,omitempty"`
}

// ApprovalRule
type ApprovalRule struct {
	Category ApprovalCategory `json:"category"`
	Pattern  string           `json:"pattern"`
	Effect   ApprovalEffect   `json:"effect"`
}

// ApprovalRuleCitation
type ApprovalRuleCitation struct {
	Category string `json:"category"`
	Pattern  string `json:"pattern"`
	Effect   string `json:"effect"`
	Command  string `json:"command,omitempty"`
	UnitID   string `json:"unit_id,omitempty"`
	PackID   string `json:"pack_id,omitempty"`
	Scope    string `json:"scope,omitempty"`
}

// ApprovalSecretRecipient Reviewed handoff identity. It does not assert onward delivery or authentication.
type ApprovalSecretRecipient struct {
	Label   string                        `json:"label"`
	Surface ApprovalSecretSurface         `json:"surface"`
	Kind    ApprovalSecretDestinationKind `json:"kind"`
}

// ApprovalSubject
type ApprovalSubject struct {
	Kind    ApprovalSubjectKind `json:"kind"`
	Title   string              `json:"title"`
	Summary string              `json:"summary,omitempty"`
	Targets []ApprovalTarget    `json:"targets"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ApprovalSubject) MarshalJSON() ([]byte, error) {
	type wire ApprovalSubject
	value := wire(v)
	if value.Targets == nil {
		value.Targets = []ApprovalTarget{}
	}
	return literaljson.Marshal(value)
}

// ApprovalTarget
type ApprovalTarget struct {
	Kind           ApprovalTargetKind    `json:"kind"`
	Label          string                `json:"label"`
	IdentityStatus PackageIdentityStatus `json:"identity_status,omitempty"`
	// Listeners holding the reviewed local ports, on local listen and loopback connect targets.
	Holders []LoopbackListenerHolder `json:"holders,omitempty"`
	Details map[string]any           `json:"details,omitempty"`
}

// ArtifactEvent A durable visual artifact was written or deleted. Clients re-read the artifact list for metadata and reference counts; written events carry content_hash so byte caches only invalidate when stored bytes change.
type ArtifactEvent struct {
	ArtifactID string `json:"artifact_id"`
	ProjectID  string `json:"project_id"`
	// Producing (holder) session, when one is known.
	SessionID string `json:"session_id,omitempty"`
	// Session tree that resolves the event, when one is known.
	RootSessionID string           `json:"root_session_id,omitempty"`
	Op            ArtifactChangeOp `json:"op"`
	// SHA-256 hex digest of stored bytes when op is written.
	ContentHash string `json:"content_hash,omitempty"`
}

// ArtifactListFacets Filter facets across live artifacts in the project, returned on the first page.
type ArtifactListFacets struct {
	// Producer session IDs for live artifacts in the project, newest first.
	SessionIDs []string `json:"session_ids"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ArtifactListFacets) MarshalJSON() ([]byte, error) {
	type wire ArtifactListFacets
	value := wire(v)
	if value.SessionIDs == nil {
		value.SessionIDs = []string{}
	}
	return literaljson.Marshal(value)
}

// ArtifactListItem Metadata-only durable artifact row (no bytes, no host paths)
type ArtifactListItem struct {
	ID     string               `json:"id"`
	Mime   string               `json:"mime"`
	Source VisualArtifactSource `json:"source"`
	// Lowercase hex SHA-256 digest of the unencoded artifact body.
	ContentHash    string `json:"content_hash,omitempty"`
	Caption        string `json:"caption,omitempty"`
	EvidenceHandle string `json:"evidence_handle,omitempty"`
	// Held browser page that produced live-tool media.
	PageID        string     `json:"page_id,omitempty"`
	SessionID     string     `json:"session_id"`
	WorkflowRunID string     `json:"workflow_run_id,omitempty"`
	ToolCallID    string     `json:"tool_call_id,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	RecordedAt    *time.Time `json:"recorded_at,omitempty"`
	DurationMS    int64      `json:"duration_ms,omitempty"`
	// Message that produced or presented this artifact when known
	OriginMessageID string `json:"origin_message_id,omitempty"`
	// What would break if this artifact were deleted, counted by kind. Absent or empty means nothing durable claims it.
	References []ArtifactReferenceCount `json:"references,omitempty"`
}

// ArtifactListResponse
type ArtifactListResponse struct {
	Artifacts []ArtifactListItem `json:"artifacts"`
	// Opaque cursor for the next project artifact page; empty at the end.
	NextCursor string              `json:"next_cursor,omitempty"`
	Facets     *ArtifactListFacets `json:"facets,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ArtifactListResponse) MarshalJSON() ([]byte, error) {
	type wire ArtifactListResponse
	value := wire(v)
	if value.Artifacts == nil {
		value.Artifacts = []ArtifactListItem{}
	}
	return literaljson.Marshal(value)
}

// ArtifactReferenceCount
type ArtifactReferenceCount struct {
	Kind  ArtifactReferenceKind `json:"kind"`
	Count int                   `json:"count"`
}

// AskQuiet One chat-keyed ask suppression (not authority). Listed beside grants by GET /v1/approval-grants; revoked via the same bulk revoke endpoint using quiet_ ids.
type AskQuiet struct {
	// Host-classified elevated authority; empty for ordinary approvals.
	ElevatedEffects []ElevatedAccessEffect `json:"elevated_effects,omitempty"`
	// Opaque id with quiet_ prefix.
	ID            string `json:"id"`
	ChatSessionID string `json:"chat_session_id"`
	// Host quiet key (reason segment, plus seam/host for secrets).
	Key   string `json:"key"`
	Label string `json:"label"`
	// Absent for the chat rung (until the chat is deleted or the quiet is revoked).
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// Asks skipped while this quiet was live.
	Suppressed int       `json:"suppressed"`
	CreatedAt  time.Time `json:"created_at"`
	// Root chat title when known, for Saved approvals grouping.
	SessionTitle string `json:"session_title,omitempty"`
}

// AttachProjectRootRequest
type AttachProjectRootRequest struct {
	Path string `json:"path"`
	// Display label doubling as the @label addressing token; unique per project (case-insensitive). Blank = derived from the folder basename.
	Label     string `json:"label,omitempty"`
	IsPrimary *bool  `json:"is_primary,omitempty"`
}

// AttachmentCapabilities Composer affordances, grouped by the plane each byte bound protects. These let the client show limits before an upload; admission is decided by the host on the upload route, never here.
type AttachmentCapabilities struct {
	// Composer plane — a UTF-8 plain-text paste at or above this size becomes a text attachment
	AutoAttachPasteBytes int `json:"auto_attach_paste_bytes"`
	// Prompt plane — largest UTF-8 user-prose body accepted inline
	MaxInlineTextBytes int `json:"max_inline_text_bytes"`
	// Byte-carrying attachments permitted on one turn
	MaxAttachments int `json:"max_attachments"`
	// Jailed coordinate references permitted on one turn
	MaxReferences int `json:"max_references"`
	MaxImages     int `json:"max_images"`
	// Transport plane — largest single upload body accepted off the wire
	MaxUploadBytes int64 `json:"max_upload_bytes"`
	// Transport plane — largest raster accepted
	MaxImageBytes int64 `json:"max_image_bytes"`
	// Materialization plane — largest body permitted to land on disk
	MaxBodyBytes int64 `json:"max_body_bytes"`
	// Materialization plane — total attachment bytes one turn may reference
	MaxTurnBytes int64 `json:"max_turn_bytes"`
	// Prompt plane — ordinary per-body preview ceiling
	MaxBodyPreviewBytes int `json:"max_body_preview_bytes"`
	// Prompt plane — per-body preview ceiling for text at or above auto_attach_paste_bytes
	MaxLargeTextPreviewBytes int `json:"max_large_text_preview_bytes"`
	// Prompt plane — aggregate body-preview bytes admitted across all attachments and references on one turn
	MaxTurnPreviewBytes int `json:"max_turn_preview_bytes"`
	// Largest body the host will parse as a document (extraction is in-memory)
	MaxDocumentBytes int64 `json:"max_document_bytes"`
	// Largest video the host decodes for its frames (the decoder holds it in memory)
	MaxVideoBytes  int64    `json:"max_video_bytes"`
	ImageMIMETypes []string `json:"image_mime_types"`
	// Video containers the host accepts; whether a file's codec plays is decided at upload
	VideoMIMETypes []string `json:"video_mime_types"`
	TextMIMETypes  []string `json:"text_mime_types"`
	TextExtensions []string `json:"text_extensions"`
	TextBasenames  []string `json:"text_basenames"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v AttachmentCapabilities) MarshalJSON() ([]byte, error) {
	type wire AttachmentCapabilities
	value := wire(v)
	if value.ImageMIMETypes == nil {
		value.ImageMIMETypes = []string{}
	}
	if value.VideoMIMETypes == nil {
		value.VideoMIMETypes = []string{}
	}
	if value.TextMIMETypes == nil {
		value.TextMIMETypes = []string{}
	}
	if value.TextExtensions == nil {
		value.TextExtensions = []string{}
	}
	if value.TextBasenames == nil {
		value.TextBasenames = []string{}
	}
	return literaljson.Marshal(value)
}

// AttachmentUploadResponse Receipt for one materialized attachment body.
type AttachmentUploadResponse struct {
	// Stable sha256 id over the stored body and sanitized filename
	BlobID string `json:"blob_id"`
	// Sanitized leaf name the host stored the body under
	Filename string `json:"filename"`
	// Media type the host detected from the stored bytes
	Mime string         `json:"mime"`
	Kind AttachmentKind `json:"kind"`
	// Materialized byte count after any container was decoded away
	Bytes int64                 `json:"bytes"`
	Video *AttachmentVideoFacts `json:"video,omitempty"`
}

// AttachmentVideoFacts What the host's decoder read from a video at upload. Present only on video receipts; a video the decoder cannot play is refused instead.
type AttachmentVideoFacts struct {
	DurationMs int `json:"duration_ms"`
	Width      int `json:"width"`
	Height     int `json:"height"`
}

// AttentionRow
type AttentionRow struct {
	SessionID string `json:"session_id"`
	ProjectID string `json:"project_id"`
	// Project display name; omitted while the project is still unnamed.
	ProjectName string `json:"project_name,omitempty"`
	// Session display title; omitted until set.
	Title  string          `json:"title,omitempty"`
	Class  AttentionClass  `json:"class"`
	Reason AttentionReason `json:"reason"`
	// When the session entered this class, as the host best knows it — checkpoint or ask creation time for `needs_you`, the turn's completion time for `finished`, last session update otherwise. Clients sort on class first and use this only to break ties and render an age.
	SinceAt time.Time `json:"since_at"`
}

// AttentionView
type AttentionView struct {
	// Every non-idle session across every project, worst class first. A device-wide view: it tells the user about the projects they are not currently looking at.
	Rows []AttentionRow `json:"rows"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v AttentionView) MarshalJSON() ([]byte, error) {
	type wire AttentionView
	value := wire(v)
	if value.Rows == nil {
		value.Rows = []AttentionRow{}
	}
	return literaljson.Marshal(value)
}

// BackgroundProcess
type BackgroundProcess struct {
	Output            *BackgroundProcessOutput           `json:"output,omitempty"`
	ProcessID         string                             `json:"process_id"`
	Running           bool                               `json:"running"`
	Liveness          JobLiveness                        `json:"liveness,omitempty"`
	Stages            []BackgroundProcessStage           `json:"stages,omitempty"`
	ExitCode          *int                               `json:"exit_code,omitempty"`
	Activity          *BackgroundProcessActivity         `json:"activity,omitempty"`
	TerminationReason BackgroundProcessTerminationReason `json:"termination_reason,omitempty"`
}

// BackgroundProcessActivity The settled command activity, including handled nonzero exits.
type BackgroundProcessActivity struct {
	State   CommandActivityState `json:"state"`
	Outcome string               `json:"outcome"`
}

// BackgroundProcessChunk
type BackgroundProcessChunk struct {
	// Byte offset of the first process output byte this chunk covers.
	Offset int64  `json:"offset"`
	Stream string `json:"stream"`
	Text   string `json:"text"`
}

// BackgroundProcessEvent
type BackgroundProcessEvent struct {
	ProcessID string `json:"process_id"`
	SessionID string `json:"session_id"`
	Stream    string `json:"stream"`
	Text      string `json:"text,omitempty"`
	// Byte offset just past the process output this event reflects.
	EndOffset         int64                              `json:"end_offset"`
	Running           bool                               `json:"running"`
	Liveness          JobLiveness                        `json:"liveness,omitempty"`
	ExitCode          *int                               `json:"exit_code,omitempty"`
	Activity          *BackgroundProcessActivity         `json:"activity,omitempty"`
	TerminationReason BackgroundProcessTerminationReason `json:"termination_reason,omitempty"`
	Truncated         bool                               `json:"truncated,omitempty"`
	// Replace previously projected text instead of appending it.
	Reset bool `json:"reset,omitempty"`
}

// BackgroundProcessListResponse
type BackgroundProcessListResponse struct {
	Processes []BackgroundProcess `json:"processes"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v BackgroundProcessListResponse) MarshalJSON() ([]byte, error) {
	type wire BackgroundProcessListResponse
	value := wire(v)
	if value.Processes == nil {
		value.Processes = []BackgroundProcess{}
	}
	return literaljson.Marshal(value)
}

// BackgroundProcessOutput The screened tail of one process's retained output, bounded by the host. It is a snapshot, not a page: live output continues on the process event topic.
type BackgroundProcessOutput struct {
	ProcessID string                   `json:"process_id"`
	Chunks    []BackgroundProcessChunk `json:"chunks"`
	Running   bool                     `json:"running"`
	Liveness  JobLiveness              `json:"liveness,omitempty"`
	// Earlier output was evicted from the host buffer or cut from this snapshot.
	Truncated         bool                               `json:"truncated,omitempty"`
	ExitCode          *int                               `json:"exit_code,omitempty"`
	Activity          *BackgroundProcessActivity         `json:"activity,omitempty"`
	TerminationReason BackgroundProcessTerminationReason `json:"termination_reason,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v BackgroundProcessOutput) MarshalJSON() ([]byte, error) {
	type wire BackgroundProcessOutput
	value := wire(v)
	if value.Chunks == nil {
		value.Chunks = []BackgroundProcessChunk{}
	}
	return literaljson.Marshal(value)
}

// BackgroundProcessStage
type BackgroundProcessStage struct {
	Command string `json:"command"`
	// Absent while the stage has not exited, and for a stage a sequencing operator skipped. A skipped stage reached no status, so reporting 0 would read as success.
	ExitCode *int `json:"exit_code,omitempty"`
	// The stage never ran: the preceding group's exit status did not satisfy the connector joining them.
	Skipped bool `json:"skipped,omitempty"`
	// Operator joining this stage to the previous one. Absent on the first stage. `|` wires the previous stage's stdout into this one; the rest gate on the previous group's exit status.
	Connector string `json:"connector,omitempty"`
}

// BackgroundProcessStopResult
type BackgroundProcessStopResult struct {
	ProcessID string `json:"process_id"`
	// The host requested termination; this does not assert process exit.
	StopRequested bool `json:"stop_requested"`
	// True until the host has observed terminal process state. Wait for the process event instead of repeating stop.
	Running           bool                               `json:"running"`
	Liveness          JobLiveness                        `json:"liveness,omitempty"`
	ExitCode          *int                               `json:"exit_code,omitempty"`
	TerminationReason BackgroundProcessTerminationReason `json:"termination_reason,omitempty"`
}

// BackupCapabilities
type BackupCapabilities struct {
	FormatVersion    int   `json:"format_version"`
	SchemaRevision   int   `json:"schema_revision"`
	MaxArchiveBytes  int64 `json:"max_archive_bytes"`
	MaxExpandedBytes int64 `json:"max_expanded_bytes"`
}

// BackupRestoreResult
type BackupRestoreResult struct {
	// True when the staged restore must be applied on the next launch
	RestartRequired bool `json:"restart_required"`
	// Absolute path of the restore transaction's recovery copy
	RecoveryCopyPath string `json:"recovery_copy_path"`
}

// BeginManagedSecretRevealRequest Starts one installed-app reveal. The native shell supplies its actual calling window label; it is bound into the proof payload and audit record, but it is not an authorization identity.
type BeginManagedSecretRevealRequest struct {
	WindowLabel string `json:"window_label"`
}

// BeginUnlockChallengeRequest Starts presence verification for one pending option that sends values a person stored while their chat is locked. The challenge binds the checkpoint, the option, the exact plan, and the deciding person.
type BeginUnlockChallengeRequest struct {
	OptionID string `json:"option_id"`
	// Native calling window label, bound into the proof; not an authorization identity.
	WindowLabel string `json:"window_label"`
}

// BlobComparisonSource
type BlobComparisonSource struct {
	Kind          string `json:"kind"`
	RootID        string `json:"root_id"`
	BlobOid       string `json:"blob_oid"`
	BeforeBlobOid string `json:"before_blob_oid,omitempty"`
	DisplayPath   string `json:"display_path,omitempty"`
}

// Blueprint
type Blueprint struct {
	// Outcome of the continuing action that produced this response.
	ContinuationID string `json:"continuation_id,omitempty"`
	ID             string `json:"id"`
	ProjectID      string `json:"project_id"`
	Title          string `json:"title"`
	// Project-relative path under the overlay blueprints/ directory
	Path             string `json:"path"`
	SourceWorkflowID string `json:"source_workflow_id,omitempty"`
	Content          string `json:"content"`
	// Blueprint content with the server-read tasks block removed for preview rendering.
	DisplayContent *string `json:"display_content,omitempty"`
	// SHA-256 hex digest of content, matching the digest approval binds to.
	ContentDigest string `json:"content_digest,omitempty"`
	// Parsed and validated task list from content. Omitted when task parsing was refused.
	Tasks []BlueprintTask `json:"tasks,omitempty"`
	// Reason the server refused the task block in content.
	TasksError          *BlueprintTasksError `json:"tasks_error,omitempty"`
	Status              BlueprintStatus      `json:"status"`
	Version             int                  `json:"version"`
	CompatibleWorkflows []string             `json:"compatible_workflows,omitempty"`
	// When the blueprint file was last written. A file carries no creation time.
	UpdatedAt time.Time `json:"updated_at"`
}

// BlueprintApproveRequest
type BlueprintApproveRequest struct {
	Note             string `json:"note,omitempty"`
	WorkflowRunID    string `json:"workflow_run_id"`
	ExpectedRevision int64  `json:"expected_revision"`
	ContentDigest    string `json:"content_digest"`
}

// BlueprintListResponse
type BlueprintListResponse struct {
	Blueprints []BlueprintSummary `json:"blueprints"`
	// Present and true when older blueprints were cut from this answer.
	Truncated bool `json:"truncated,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v BlueprintListResponse) MarshalJSON() ([]byte, error) {
	type wire BlueprintListResponse
	value := wire(v)
	if value.Blueprints == nil {
		value.Blueprints = []BlueprintSummary{}
	}
	return literaljson.Marshal(value)
}

// BlueprintMeta
type BlueprintMeta struct {
	// Project-relative path under the overlay blueprints/ directory
	BlueprintPath string                    `json:"blueprint_path"`
	Revision      int                       `json:"revision"`
	RevisionKey   string                    `json:"revision_key"`
	Status        BlueprintTranscriptStatus `json:"status"`
	// Card chrome state. `rejected` is the terminal record for a run that ended with the blueprint still a draft — the human answered no, or the run was superseded; status carries which. `unknown` is a run on a phase that declares no role, such as a run pinned to a workflow version from before roles were declared.
	Phase          BlueprintCardPhase `json:"phase"`
	PhaseLabel     string             `json:"phase_label"`
	BlueprintTitle string             `json:"blueprint_title"`
	CanApprove     bool               `json:"can_approve"`
	Collapsed      bool               `json:"collapsed"`
	ShowActions    bool               `json:"show_actions"`
}

// BlueprintSummary
type BlueprintSummary struct {
	ID string `json:"id"`
	// Display label resolved from compatible workflows.
	Label string `json:"label"`
	Title string `json:"title"`
	// Project-relative path under the overlay blueprints/ directory
	Path                string          `json:"path"`
	SourceWorkflowID    string          `json:"source_workflow_id,omitempty"`
	Status              BlueprintStatus `json:"status"`
	Version             int             `json:"version"`
	CompatibleWorkflows []string        `json:"compatible_workflows,omitempty"`
	UpdatedAt           time.Time       `json:"updated_at"`
}

// BlueprintTask
type BlueprintTask struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Files     []string `json:"files,omitempty"`
	DependsOn []string `json:"depends_on,omitempty"`
	Verify    []string `json:"verify,omitempty"`
	// True when synthesized because the blueprint declared no explicit task list.
	Default bool `json:"default"`
}

// BlueprintTasksError
type BlueprintTasksError struct {
	Reason    string `json:"reason"`
	Task      string `json:"task,omitempty"`
	OtherTask string `json:"other_task,omitempty"`
	Message   string `json:"message"`
}

// BoardEvent
type BoardEvent struct {
	ProjectID   string           `json:"project_id"`
	SessionID   string           `json:"session_id,omitempty"`
	Snapshot    BoardView        `json:"snapshot"`
	DetailLevel BoardDetailLevel `json:"detail_level"`
}

// BoardForensicWorkers Present only when detail_level is forensic. Full worker job records for host debugging — not for routine coordination.
type BoardForensicWorkers struct {
	Notice string       `json:"notice"`
	Tasks  []WorkerTask `json:"tasks"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v BoardForensicWorkers) MarshalJSON() ([]byte, error) {
	type wire BoardForensicWorkers
	value := wire(v)
	if value.Tasks == nil {
		value.Tasks = []WorkerTask{}
	}
	return literaljson.Marshal(value)
}

// BoardGitRepoLine
type BoardGitRepoLine struct {
	RepoID        string `json:"repo_id"`
	Label         string `json:"label"`
	Branch        string `json:"branch,omitempty"`
	Dirty         bool   `json:"dirty"`
	StagedCount   int    `json:"staged_count"`
	UnstagedCount int    `json:"unstaged_count"`
}

// BoardGitSlice
type BoardGitSlice struct {
	Available bool `json:"available"`
	// Absent when the active folder is not in a git repository.
	RepoID          string             `json:"repo_id,omitempty"`
	Label           string             `json:"label"`
	Branch          string             `json:"branch,omitempty"`
	HeadShort       string             `json:"head_short,omitempty"`
	Dirty           bool               `json:"dirty"`
	StagedCount     int                `json:"staged_count"`
	UnstagedCount   int                `json:"unstaged_count"`
	Others          []BoardGitRepoLine `json:"others"`
	OthersTruncated int                `json:"others_truncated"`
	Worktree        *BoardGitWorktree  `json:"worktree,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v BoardGitSlice) MarshalJSON() ([]byte, error) {
	type wire BoardGitSlice
	value := wire(v)
	if value.Others == nil {
		value.Others = []BoardGitRepoLine{}
	}
	return literaljson.Marshal(value)
}

// BoardGitWorktree The session's own checkout when it has one. Absent for a session working directly in the project's folders.
type BoardGitWorktree struct {
	Branch      string `json:"branch"`
	BaseBranch  string `json:"base_branch"`
	AheadOfBase int    `json:"ahead_of_base"`
	BehindBase  int    `json:"behind_base"`
	Dirty       bool   `json:"dirty"`
}

// BoardScanCompareSlice
type BoardScanCompareSlice struct {
	// Previous complete assessment used for auto-compare.
	BaselineAssessmentID string                 `json:"baseline_assessment_id,omitempty"`
	ScannersCompared     int                    `json:"scanners_compared"`
	NewCount             int                    `json:"new_count"`
	ResolvedCount        int                    `json:"resolved_count"`
	NewByLevel           map[string]int         `json:"new_by_level,omitempty"`
	TopNew               []BoardScanCompareStub `json:"top_new,omitempty"`
}

// BoardScanCompareStub
type BoardScanCompareStub struct {
	File   string `json:"file"`
	RuleID string `json:"rule_id"`
}

// BoardScanSummary
type BoardScanSummary struct {
	AssessmentID     string             `json:"assessment_id"`
	SourceSnapshotID string             `json:"source_snapshot_id,omitempty"`
	CoverageStatus   ScanCoverageStatus `json:"coverage_status,omitempty"`
	ScannerCount     int                `json:"scanner_count"`
	Status           CodeScanStatus     `json:"status"`
	Categories       []ScanCategory     `json:"categories,omitempty"`
	FindingsCount    int                `json:"findings_count"`
	HeadShort        string             `json:"head_short,omitempty"`
	FindingsByLevel  map[string]int     `json:"findings_by_level,omitempty"`
	FindingsByKind   map[string]int     `json:"findings_by_kind,omitempty"`
	// SAST rows still mapped to SCAN_FINDING_UNMAPPED.
	UnmappedCount  int                    `json:"unmapped_count,omitempty"`
	TopLocations   []BoardScanTopLocation `json:"top_locations,omitempty"`
	WarningSummary []ScanWarningSummary   `json:"warning_summary,omitempty"`
	Error          string                 `json:"error,omitempty"`
	Trigger        ScanTrigger            `json:"trigger,omitempty"`
	CreatedAt      time.Time              `json:"created_at"`
	CompletedAt    *time.Time             `json:"completed_at,omitempty"`
	StartedAt      *time.Time             `json:"started_at,omitempty"`
	LongRunning    bool                   `json:"long_running"`
}

// BoardScanTopLocation
type BoardScanTopLocation struct {
	URI       string `json:"uri"`
	StartLine int    `json:"start_line,omitempty"`
}

// BoardScansSlice
type BoardScansSlice struct {
	CurrentAssessment *BoardScanSummary      `json:"current_assessment,omitempty"`
	LatestAttempt     *BoardScanSummary      `json:"latest_attempt,omitempty"`
	Compare           *BoardScanCompareSlice `json:"compare,omitempty"`
}

// BoardView Slim pack board view. Use detail_level=forensic only when you need full worker job records including workspace baselines.
type BoardView struct {
	// Coordinator session this board snapshot belongs to.
	SessionID string `json:"session_id,omitempty"`
	// One-line coordination headline (worker counts, merge status, conflicts).
	Summary string           `json:"summary"`
	Repo    RepoBrief        `json:"repo"`
	Git     *BoardGitSlice   `json:"git,omitempty"`
	Scans   *BoardScansSlice `json:"scans,omitempty"`
	// Open workers in the session, needing the coordinator and most recent first.
	Workers []BoardWorker `json:"workers,omitempty"`
	// Opaque cursor for the next page of workers when workers_has_more is true.
	WorkersNextCursor string                `json:"workers_next_cursor,omitempty"`
	WorkersHasMore    bool                  `json:"workers_has_more,omitempty"`
	WorkersOmitted    int                   `json:"workers_omitted,omitempty"`
	OverlayMergePlan  *OverlayMergePlan     `json:"overlay_merge_plan,omitempty"`
	ActiveWorkflowRun *WorkflowRun          `json:"active_workflow_run,omitempty"`
	ForensicWorkers   *BoardForensicWorkers `json:"forensic_workers,omitempty"`
	Cost              *CostSummary          `json:"cost"`
	PackContentHash   string                `json:"pack_content_hash"`
	DetailLevel       BoardDetailLevel      `json:"detail_level"`
	Board             string                `json:"board"`
	BoardChars        int                   `json:"board_chars"`
	Truncated         bool                  `json:"truncated"`
	TruncatedSections []string              `json:"truncated_sections,omitempty"`
	GeneratedAt       string                `json:"generated_at"`
	NowLine           string                `json:"now_line"`
}

// BoardWorker One worker as its coordinator sees it, with the state admission reads.
type BoardWorker struct {
	// Durable worker record identity across rounds.
	WorkerID  string `json:"worker_id,omitempty"`
	Name      string `json:"name"`
	AgentType string `json:"agent_type"`
	// Child session reused across rounds once spawned.
	ChildSessionID string `json:"child_session_id,omitempty"`
	// Latest round job identity when at least one round exists.
	LatestJobID string `json:"latest_job_id,omitempty"`
	// Latest 1-based round ordinal when at least one round exists.
	Round          int                        `json:"round,omitempty"`
	ScopeMode      string                     `json:"scope_mode,omitempty"`
	WorkspaceState WorkerRosterWorkspaceState `json:"workspace_state,omitempty"`
	State          WorkerState                `json:"state"`
	Reason         WorkerStateReason          `json:"reason,omitempty"`
	// Derived display label for state and reason.
	StateLabel string `json:"state_label,omitempty"`
	// The worker's latest instruction, else its brief, clipped to one line.
	About string `json:"about,omitempty"`
	// The pending decision an asking worker waits on.
	Question string `json:"question,omitempty"`
	// Active wait lease reason when the round is parked.
	ParkedReason string `json:"parked_reason,omitempty"`
	// Active wait lease deadline when the round is parked.
	ParkedUntilAt string `json:"parked_until_at,omitempty"`
	// Handle of the worker's latest result.
	ResultHandle      string                  `json:"result_handle,omitempty"`
	ResultDisposition WorkerResultDisposition `json:"result_disposition,omitempty"`
	// Coordinator reason recorded when the latest result is shelved.
	ShelveReason string `json:"shelve_reason,omitempty"`
	// Derived display label for result_disposition.
	DispositionLabel string `json:"disposition_label,omitempty"`
	// Derived display label for workspace_state.
	WorkspaceLabel string `json:"workspace_label,omitempty"`
	// Worker messages not yet read by the coordinator.
	UnreadMessageCount int `json:"unread_message_count,omitempty"`
	// Open worker reply requests waiting for a coordinator answer.
	RepliesWaiting int `json:"replies_waiting,omitempty"`
	// Host-owned revision that changes on every message arrival, read, block, round opening, or reply-state transition.
	MessageHistoryRevision int64 `json:"message_history_revision,omitempty"`
	// Most recent activity timestamp for recency ordering.
	UpdatedAt      string             `json:"updated_at,omitempty"`
	ReadPaths      []string           `json:"read_paths,omitempty"`
	ReadOmitted    int                `json:"read_omitted,omitempty"`
	ChangedPaths   []string           `json:"changed_paths,omitempty"`
	ChangedOmitted int                `json:"changed_omitted,omitempty"`
	MissingWork    *WorkerMissingWork `json:"missing_work,omitempty"`
	// Repo-relative paths held in path_reservations by the worker's live round.
	Reservations []string `json:"reservations,omitempty"`
}

// BriefingEvent A snapshot of one target, or a reset clearing earlier epochs for the listed profiles.
type BriefingEvent struct {
	Kind       string            `json:"kind"`
	Snapshot   *BriefingSnapshot `json:"snapshot,omitempty"`
	ProfileIds []string          `json:"profile_ids,omitempty"`
	CacheEpoch string            `json:"cache_epoch,omitempty"`
}

// BriefingEvidenceRef An immutable evidence record; its id derives from the ordered section manifest hashes.
type BriefingEvidenceRef struct {
	ProjectID string `json:"project_id"`
	RecordID  string `json:"record_id"`
}

// BriefingLinkedIntent Provenance only; a purpose section is reused by hash, not from this field.
type BriefingLinkedIntent struct {
	Text         string `json:"text"`
	CheckpointID string `json:"checkpoint_id"`
	ActionID     string `json:"action_id"`
	Scope        string `json:"scope"`
}

// BriefingOutcome
type BriefingOutcome struct {
	State     string `json:"state"`
	ReceiptID string `json:"receipt_id,omitempty"`
	ExitCode  *int   `json:"exit_code,omitempty"`
}

// BriefingRecord
type BriefingRecord struct {
	RecordID       string                  `json:"record_id"`
	ProfileID      string                  `json:"profile_id"`
	ProfileVersion string                  `json:"profile_version"`
	Method         string                  `json:"method"`
	AttemptTrigger string                  `json:"attempt_trigger,omitempty"`
	CreatedAt      string                  `json:"created_at"`
	Sections       []BriefingRecordSection `json:"sections"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v BriefingRecord) MarshalJSON() ([]byte, error) {
	type wire BriefingRecord
	value := wire(v)
	if value.Sections == nil {
		value.Sections = []BriefingRecordSection{}
	}
	return literaljson.Marshal(value)
}

// BriefingRecordItem
type BriefingRecordItem struct {
	Key        string `json:"key"`
	Role       string `json:"role"`
	SourceKind string `json:"source_kind"`
	Ref        string `json:"ref,omitempty"`
	Revision   string `json:"revision,omitempty"`
	Inclusion  string `json:"inclusion"`
	Reason     string `json:"reason,omitempty"`
	// The excerpt submitted; absent for items that were not sent.
	Text string `json:"text,omitempty"`
	// How the stored text reads; absent on records stored before the host declared it.
	TextForm BriefingTextForm `json:"text_form,omitempty"`
}

// BriefingRecordSection
type BriefingRecordSection struct {
	SectionID    string `json:"section_id"`
	ManifestHash string `json:"manifest_hash"`
	// False when the reader cannot read every item this section used.
	Available       bool                    `json:"available"`
	Result          *BriefingSummarySection `json:"result,omitempty"`
	TemplateID      string                  `json:"template_id,omitempty"`
	TemplateVersion string                  `json:"template_version,omitempty"`
	Items           []BriefingRecordItem    `json:"items,omitempty"`
}

// BriefingRequest
type BriefingRequest struct {
	ProfileID string `json:"profile_id"`
	// SourceStepBriefingTarget, ToolActivityBriefingTarget or WorkerResultBriefingTarget, validated against profile_id.
	TargetRef map[string]any `json:"target_ref"`
	Trigger   string         `json:"trigger,omitempty"`
}

// BriefingResult
type BriefingResult struct {
	Summary     []BriefingSummarySection `json:"summary"`
	EvidenceRef BriefingEvidenceRef      `json:"evidence_ref"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v BriefingResult) MarshalJSON() ([]byte, error) {
	type wire BriefingResult
	value := wire(v)
	if value.Summary == nil {
		value.Summary = []BriefingSummarySection{}
	}
	return literaljson.Marshal(value)
}

// BriefingSectionFailure
type BriefingSectionFailure struct {
	SectionID string               `json:"section_id"`
	Stage     BriefingFailureStage `json:"stage"`
	Kind      BriefingFailureKind  `json:"kind"`
}

// BriefingSnapshot
type BriefingSnapshot struct {
	ProfileID        string         `json:"profile_id"`
	ProfileVersion   string         `json:"profile_version"`
	TargetKey        string         `json:"target_key"`
	ScopeFingerprint string         `json:"scope_fingerprint"`
	Target           map[string]any `json:"target"`
	// Decimal integer; compare numerically.
	CacheEpoch string `json:"cache_epoch"`
	// Decimal integer; zero only while absent.
	Revision        string                `json:"revision"`
	Status          BriefingAttemptStatus `json:"status"`
	AttemptID       string                `json:"attempt_id,omitempty"`
	AttemptTrigger  string                `json:"attempt_trigger,omitempty"`
	InvocationClass string                `json:"invocation_class,omitempty"`
	// Present while pending; ask again after it if no terminal event arrived.
	ReconcileAfterAt string          `json:"reconcile_after_at,omitempty"`
	Result           *BriefingResult `json:"result,omitempty"`
	// Sections an active attempt is still producing, in profile order.
	PendingSections []string `json:"pending_sections"`
	// Typed failures from the latest failed attempt, in profile order.
	SectionFailures   []BriefingSectionFailure `json:"section_failures"`
	RegenerateOutcome string                   `json:"regenerate_outcome,omitempty"`
	LinkedIntent      *BriefingLinkedIntent    `json:"linked_intent,omitempty"`
	Outcome           BriefingOutcome          `json:"outcome"`
	ErrorCode         string                   `json:"error_code"`
	ErrorMessage      string                   `json:"error_message"`
	UpdatedAt         string                   `json:"updated_at,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v BriefingSnapshot) MarshalJSON() ([]byte, error) {
	type wire BriefingSnapshot
	value := wire(v)
	if value.Target == nil {
		value.Target = map[string]any{}
	}
	if value.PendingSections == nil {
		value.PendingSections = []string{}
	}
	if value.SectionFailures == nil {
		value.SectionFailures = []BriefingSectionFailure{}
	}
	return literaljson.Marshal(value)
}

// BriefingSummarySection
type BriefingSummarySection struct {
	SectionID    string `json:"section_id"`
	Text         string `json:"text"`
	ManifestHash string `json:"manifest_hash"`
	Source       string `json:"source"`
	// The result existed before this target asked for it.
	Reused          bool     `json:"reused"`
	ProviderID      string   `json:"provider_id"`
	Model           string   `json:"model"`
	EvidenceQuality []string `json:"evidence_quality"`
	CreatedAt       string   `json:"created_at"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v BriefingSummarySection) MarshalJSON() ([]byte, error) {
	type wire BriefingSummarySection
	value := wire(v)
	if value.EvidenceQuality == nil {
		value.EvidenceQuality = []string{}
	}
	return literaljson.Marshal(value)
}

// CLIOpenEvent A `lycaon open` invocation that the host resolved but did not enact. Device-scoped, so it reaches the window whatever project it is showing. `open` names a project that already exists and may be switched to directly — the human typing the command is the explicit action. `create` only proposes a root: minting a project is a durable act that needs trust, so Den confirms rather than the CLI deciding.
type CLIOpenEvent struct {
	Action CLIOpenAction `json:"action"`
	// Resolved project for `open`; null for `create`.
	ProjectID *string `json:"project_id,omitempty"`
	// Absolute canonical path the CLI resolved. The proposed root for `create`; for `open`, the path that matched, which may be a subdirectory of the project root rather than the root itself.
	Path string `json:"path"`
}

// CacheSavings Same-token input-price comparison, including cache-write premiums. May be negative; excludes unpriced cache tokens and is not a prediction of future savings.
type CacheSavings struct {
	EstimatedNanoUsd int64 `json:"estimated_nano_usd"`
	UnpricedTokens   int   `json:"unpriced_tokens"`
}

// CancelWatchResponse
type CancelWatchResponse struct {
	Watch   AgentWatch        `json:"watch"`
	Receipt AgentWatchReceipt `json:"receipt"`
}

// CatastrophicDetail Support-report facts for a catastrophic result, shown on the stop screen and copyable by the user.
// This is the one payload a user can read before the app is usable, so it is what gets pasted into a public issue. Every field is an allowlisted, machine-anonymous fact. It excludes: absolute paths, anything under the user's home directory, hostname, user name, project or session ids, project names, provider ids, environment dumps, and log tails. The host builds it at one chokepoint so redaction cannot be bypassed per probe.
type CatastrophicDetail struct {
	// The user-notice code, e.g. `OS_BELOW_FLOOR`.
	Code string `json:"code,omitempty"`
	// Which declared resolution applied.
	Resolution string `json:"resolution,omitempty"`
	// Stable probe id that produced the result.
	ProbeID string `json:"probe_id,omitempty"`
	// Host version string.
	AppVersion string `json:"app_version,omitempty"`
	// VCS revision when the binary was stamped with one. Absent for unstamped builds rather than reported as empty.
	Build string `json:"build,omitempty"`
	// Durable store schema version the host expects.
	SchemaVersion int `json:"schema_version,omitempty"`
	// Operating system name, e.g. `macOS`.
	OSName string `json:"os_name,omitempty"`
	// Operating system version, when it could be read.
	OSVersion string `json:"os_version,omitempty"`
	// Minimum operating system version this build supports.
	OSFloor string `json:"os_floor,omitempty"`
	// CPU architecture, e.g. `arm64`.
	Arch string `json:"arch,omitempty"`
	// Human label for the configuration directory (e.g. `~/.config/paintedwolf`), never an absolute path.
	ConfigDirLabel string `json:"config_dir_label,omitempty"`
	// The probe's redacted detail map, passed through unchanged.
	Facts map[string]string `json:"facts,omitempty"`
	// When the host observed the condition.
	ObservedAt string `json:"observed_at,omitempty"`
}

// ChangedPathGroup
type ChangedPathGroup struct {
	Segment string `json:"segment"`
	Files   int    `json:"files"`
	InScope int    `json:"in_scope"`
}

// ChangedPathSummary
type ChangedPathSummary struct {
	Files              int                `json:"files"`
	Deleted            int                `json:"deleted"`
	Directories        int                `json:"directories"`
	Groups             []ChangedPathGroup `json:"groups,omitempty"`
	GroupsOmitted      int                `json:"groups_omitted,omitempty"`
	GroupsOmittedFiles int                `json:"groups_omitted_files,omitempty"`
	Sample             []string           `json:"sample,omitempty"`
	Omitted            int                `json:"omitted,omitempty"`
	PathsRef           string             `json:"paths_ref,omitempty"`
}

// ChatComparisonSource
type ChatComparisonSource struct {
	Kind                 string            `json:"kind"`
	First                FileEditReference `json:"first"`
	Last                 FileEditReference `json:"last"`
	ExpectedBeforeSHA256 string            `json:"expected_before_sha256,omitempty"`
	ExpectedAfterSHA256  string            `json:"expected_after_sha256,omitempty"`
}

// ChatContentMatch
type ChatContentMatch struct {
	Offset int `json:"offset"`
	Length int `json:"length"`
}

// ChatContentPage A positional window into one retained revision. offset and end_offset are rune coordinates; reading continues by requesting offset=end_offset.
type ChatContentPage struct {
	Reference ChatContentReference `json:"reference"`
	Text      string               `json:"text"`
	// Rune offset where this window starts.
	Offset int `json:"offset"`
	// Rune offset just past this window; reference.total_runes at the end of the content.
	EndOffset int `json:"end_offset"`
	// True when this window reaches the end of the content.
	Complete bool `json:"complete"`
	// Screened provenance with rune offsets relative to this page.
	Spans []RedactedSpan   `json:"spans"`
	Rows  []ChatContentRow `json:"rows,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ChatContentPage) MarshalJSON() ([]byte, error) {
	type wire ChatContentPage
	value := wire(v)
	if value.Spans == nil {
		value.Spans = []RedactedSpan{}
	}
	return literaljson.Marshal(value)
}

// ChatContentReference Retained screened content; the inline field is a bounded preview, never a replacement for this revision.
type ChatContentReference struct {
	Field      string `json:"field"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	SHA256     string `json:"sha256"`
	TotalRunes int    `json:"total_runes"`
	SizeBytes  int    `json:"size_bytes"`
	// Number of display rows in this revision.
	Rows        int              `json:"rows"`
	PreviewRows []ChatContentRow `json:"preview_rows,omitempty"`
}

// ChatContentRow
type ChatContentRow struct {
	Index  int            `json:"index"`
	Offset int            `json:"offset"`
	Text   string         `json:"text"`
	Spans  []RedactedSpan `json:"spans"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ChatContentRow) MarshalJSON() ([]byte, error) {
	type wire ChatContentRow
	value := wire(v)
	if value.Spans == nil {
		value.Spans = []RedactedSpan{}
	}
	return literaljson.Marshal(value)
}

// ChatContentSearchPage
type ChatContentSearchPage struct {
	Matches []ChatContentMatch `json:"matches"`
	// Opaque cursor for the next search page; absent when the search reached the end of the content.
	NextCursor string `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ChatContentSearchPage) MarshalJSON() ([]byte, error) {
	type wire ChatContentSearchPage
	value := wire(v)
	if value.Matches == nil {
		value.Matches = []ChatContentMatch{}
	}
	return literaljson.Marshal(value)
}

// ChatVault Whether a chat may send values a person stored to recipients it already approved. Times are present only while unlocked.
type ChatVault struct {
	ChatSessionID string `json:"chat_session_id"`
	Unlocked      bool   `json:"unlocked"`
	UnlockedAt    string `json:"unlocked_at,omitempty"`
	// When the unlock ends unless another use extends it.
	ClosesAt string `json:"closes_at,omitempty"`
	// When the unlock ends however busy the chat is.
	ExpiresAt string `json:"expires_at,omitempty"`
}

// CheckpointDecisionMeta
type CheckpointDecisionMeta struct {
	CheckpointID string           `json:"checkpoint_id"`
	Kind         CheckpointKind   `json:"kind"`
	Status       CheckpointStatus `json:"status"`
	// Tool name shown on the card chip — presentation.tool when the plan carried one (argv tool for write-root / egress), else the proposed action tool.
	Tool string `json:"tool,omitempty"`
	// Human-facing grant subject of the decision — command, path, host, or other single subject shown on the approval card. Persisted so the durable decision chicklet stays informative after resolve.
	Subject string `json:"subject,omitempty"`
	// Argv that raised the card when subject is not already that command (write root, destination, secret, …). Empty when the subject is the reviewed command itself.
	CausingCommand string `json:"causing_command,omitempty"`
	// Secret identity line persisted from presentation.location (`origin → destination`). Empty on non-secret decisions.
	Location string `json:"location,omitempty"`
	// Explicit human direction attached to a denial. Informational only; it never grants authority for a replacement action.
	Guidance string `json:"guidance,omitempty"`
	// Every host-opaque ApprovalGrant.id installed by the selected option. Composed options can install several; the decision chicklet revokes them together.
	GrantIDs   []string           `json:"grant_ids,omitempty"`
	GrantScope ApprovalGrantScope `json:"grant_scope,omitempty"`
	// Reviewed host title of the selected lease.
	GrantTitle string `json:"grant_title,omitempty"`
}

// CheckpointEvent
type CheckpointEvent struct {
	ID           string               `json:"id"`
	SessionID    string               `json:"session_id"`
	Kind         CheckpointKind       `json:"kind"`
	Status       CheckpointStatus     `json:"status"`
	IssuedAt     time.Time            `json:"issued_at"`
	ToolApproval *ToolApprovalPayload `json:"tool_approval,omitempty"`
	ContentApply *ContentApplyPayload `json:"content_apply,omitempty"`
}

// CheckpointListResponse
type CheckpointListResponse struct {
	Checkpoints []CheckpointEvent `json:"checkpoints"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CheckpointListResponse) MarshalJSON() ([]byte, error) {
	type wire CheckpointListResponse
	value := wire(v)
	if value.Checkpoints == nil {
		value.Checkpoints = []CheckpointEvent{}
	}
	return literaljson.Marshal(value)
}

// CheckpointResponse
type CheckpointResponse struct {
	ID         string           `json:"id"`
	SessionID  string           `json:"session_id"`
	Kind       CheckpointKind   `json:"kind"`
	Status     CheckpointStatus `json:"status"`
	Result     map[string]any   `json:"result,omitempty"`
	ResolvedAt *time.Time       `json:"resolved_at,omitempty"`
}

// ChoiceTransitionUi
type ChoiceTransitionUi struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Armed bool   `json:"armed"`
}

// CitationGrounding
type CitationGrounding struct {
	Traced bool `json:"traced"`
	// No citations were required and none were supplied, because this user turn has no citable observations. Traced is true because nothing failed to trace; no observed source stands behind this message.
	EvidenceOptional      bool                              `json:"evidence_optional,omitempty"`
	HostAssembled         bool                              `json:"host_assembled,omitempty"`
	HintCode              string                            `json:"hint_code,omitempty"`
	RetryCount            int                               `json:"retry_count,omitempty"`
	ObservedPathCount     int                               `json:"observed_path_count,omitempty"`
	ObservedPathsSample   []string                          `json:"observed_paths_sample,omitempty"`
	ObservedURLCount      int                               `json:"observed_url_count,omitempty"`
	ObservedURLsSample    []string                          `json:"observed_urls_sample,omitempty"`
	Checks                []CitationGroundingCheck          `json:"checks,omitempty"`
	Findings              []CitationGroundingFinding        `json:"findings,omitempty"`
	CitedURLs             []string                          `json:"cited_urls,omitempty"`
	ProseLeakCount        int                               `json:"prose_leak_count,omitempty"`
	ProseLeaksSample      []string                          `json:"prose_leaks_sample,omitempty"`
	ProseAdvisoryCount    int                               `json:"prose_advisory_count,omitempty"`
	ProseAdvisoriesSample []string                          `json:"prose_advisories_sample,omitempty"`
	CitedEvidence         []CitationGroundingCitedEvidence  `json:"cited_evidence,omitempty"`
	EvidenceRecords       []CitationGroundingEvidenceRecord `json:"evidence_records,omitempty"`
	// How many ledger records the audit drew evidence_records from. Larger than the array when the wire cap held some back, so a reader can say "24 of 61" rather than mistake the sample for the whole ledger.
	EvidenceRecordCount int `json:"evidence_record_count,omitempty"`
}

// CitationGroundingCheck
type CitationGroundingCheck struct {
	ID     string                       `json:"id"`
	Label  string                       `json:"label"`
	Status CitationGroundingCheckStatus `json:"status"`
	// Citation checks audit typed citations; lifecycle checks audit worker activity (survey, artifact).
	Kind string `json:"kind,omitempty"`
	// A passed check that had no citations to verify.
	Vacuous bool     `json:"vacuous,omitempty"`
	Summary string   `json:"summary,omitempty"`
	Matched []string `json:"matched,omitempty"`
	Failed  []string `json:"failed,omitempty"`
}

// CitationGroundingCitedEvidence
type CitationGroundingCitedEvidence struct {
	// Host-minted evidence handle resolved from the session ledger.
	Handle string `json:"handle,omitempty"`
	Path   string `json:"path,omitempty"`
	Line   int    `json:"line,omitempty"`
	// Last line of an inclusive range starting at line. Absent for a single line.
	EndLine int             `json:"end_line,omitempty"`
	Excerpt string          `json:"excerpt,omitempty"`
	Verdict CitationVerdict `json:"verdict,omitempty"`
	// True when the cited path resolves to a regular file under the project jail; false when it is a directory, missing, or outside the jail; absent when the host did not resolve the path. Den links only when openable is not false.
	Openable *bool `json:"openable,omitempty"`
	// The tool call in this session whose result minted the cited handle. Absent for a worker leg's handle and when that tool result is no longer in the session's history.
	ToolCallID string `json:"tool_call_id,omitempty"`
}

// CitationGroundingEvidenceRecord
type CitationGroundingEvidenceRecord struct {
	Handle string `json:"handle,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Shape  string `json:"shape,omitempty"`
	// How faithfully this record reproduces what the tool observed — structured | scraped | opaque. Unrelated to Message.trust_tier, which answers whether instructions in content may be followed.
	Fidelity string `json:"fidelity,omitempty"`
	Tool     string `json:"tool,omitempty"`
	Path     string `json:"path,omitempty"`
	// Every URL this observation grounds. A web_search record carries all of its result URLs; a fetch_url record carries the single fetched page.
	URLs []string `json:"urls,omitempty"`
	Line int      `json:"line,omitempty"`
	// Last line of the first observed range; a read that returned lines 80–88 states both.
	LineEnd int `json:"line_end,omitempty"`
	// For a search record, how many matching lines the tool returned.
	MatchCount int `json:"match_count,omitempty"`
	// For a search record, how many distinct files those matches fell in.
	MatchPaths int `json:"match_paths,omitempty"`
	// Page titles the tool reported, keyed by URL. A fetch carries its page's title; a search carries one per result it returned.
	URLTitles map[string]string `json:"url_titles,omitempty"`
	Excerpt   string            `json:"excerpt,omitempty"`
	Truncated bool              `json:"truncated,omitempty"`
}

// CitationGroundingFinding
type CitationGroundingFinding struct {
	// Host-minted evidence handle resolved from the session ledger.
	Handle  string          `json:"handle,omitempty"`
	Path    string          `json:"path,omitempty"`
	Line    int             `json:"line,omitempty"`
	Excerpt string          `json:"excerpt,omitempty"`
	Verdict CitationVerdict `json:"verdict,omitempty"`
	Note    string          `json:"note,omitempty"`
	// True when the cited path resolves to a regular file under the project jail; false when it is a directory, missing, or outside the jail; absent when the host did not resolve the path. Den links only when openable is not false.
	Openable *bool `json:"openable,omitempty"`
}

// CitationVerification The validation scope declared in a structured worker completion report.
type CitationVerification struct {
	Method string `json:"method"`
	Reason string `json:"reason"`
}

// CloneProjectRequest
type CloneProjectRequest struct {
	URL string `json:"url"`
	// Existing folder the clone is created under.
	ParentDir string `json:"parent_dir"`
	// Folder name for the clone; derived from the url when omitted.
	Name string `json:"name,omitempty"`
}

// CodeScanEvent
type CodeScanEvent struct {
	ScanID         string                `json:"scan_id"`
	AssessmentID   string                `json:"assessment_id,omitempty"`
	Categories     []ScanCategory        `json:"categories"`
	Status         CodeScanStatus        `json:"status"`
	CoverageStatus ScanCoverageStatus    `json:"coverage_status,omitempty"`
	FailureCode    string                `json:"failure_code,omitempty"`
	FindingsCount  int                   `json:"findings_count"`
	Error          string                `json:"error,omitempty"`
	Guidance       []ScanGuidanceSummary `json:"guidance,omitempty"`
	Runtime        *ScanRuntimePolicy    `json:"runtime,omitempty"`
	Progress       *ScanProgress         `json:"progress,omitempty"`
	StartedAt      *time.Time            `json:"started_at,omitempty"`
	LongRunningAt  *time.Time            `json:"long_running_at,omitempty"`
	LongRunning    bool                  `json:"long_running"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CodeScanEvent) MarshalJSON() ([]byte, error) {
	type wire CodeScanEvent
	value := wire(v)
	if value.Categories == nil {
		value.Categories = []ScanCategory{}
	}
	return literaljson.Marshal(value)
}

// CodeScanPage Stable newest-first keyset page of project scan history.
type CodeScanPage struct {
	Scans []CodeScan `json:"scans"`
	// Opaque cursor for the next older page, bound to the project root set.
	NextCursor string `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CodeScanPage) MarshalJSON() ([]byte, error) {
	type wire CodeScanPage
	value := wire(v)
	if value.Scans == nil {
		value.Scans = []CodeScan{}
	}
	return literaljson.Marshal(value)
}

// CommandActivity
type CommandActivity struct {
	ID    string `json:"id"`
	Group string `json:"group"`
	// Rank of the group within its phase when naming a span of activities: 0 for setup and bookkeeping, 1 for the main work, 2 for codebase-wide passes. Headline ranking compares this, never the display group.
	HeadlineTier int                  `json:"headline_tier"`
	Phase        CommandActivityPhase `json:"phase,omitempty"`
	Label        string               `json:"label"`
	Subject      string               `json:"subject"`
	// One-line screened process command for external processes and background launches; omitted for other activities.
	ProcessTarget string `json:"process_target,omitempty"`
	// Registered session-owned background job started by this activity.
	JobHandle  string               `json:"job_handle,omitempty"`
	Directory  string               `json:"directory,omitempty"`
	Outcome    string               `json:"outcome"`
	State      CommandActivityState `json:"state"`
	StatusCode *int                 `json:"status_code,omitempty"`
	// Number of executions of the primary structural operation.
	Repetitions int `json:"repetitions,omitempty"`
	// All executions represented by this activity.
	ExecutionCount int `json:"execution_count,omitempty"`
	// Executions reporting failure, refusal or interruption, independent of the enclosing outcome.
	FailedCount  int `json:"failed_count,omitempty"`
	WaitingCount int `json:"waiting_count,omitempty"`
	// What one complete read of records found. Absent when the read was partial or repeated.
	Found            *ActionFact           `json:"found,omitempty"`
	UncertainEffects int                   `json:"uncertain_effects,omitempty"`
	CompletedEffects int                   `json:"completed_effects,omitempty"`
	Steps            []CommandActivityStep `json:"steps,omitempty"`
	// First execution of each structural step; use activity_id to page all member receipts.
	ExecutionIDs []string              `json:"execution_ids"`
	Spans        []CommandActivitySpan `json:"spans"`
	// Card for this activity; projected on read and in live snapshots, never stored.
	Action *ActionDescriptor `json:"action,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CommandActivity) MarshalJSON() ([]byte, error) {
	type wire CommandActivity
	value := wire(v)
	if value.ExecutionIDs == nil {
		value.ExecutionIDs = []string{}
	}
	if value.Spans == nil {
		value.Spans = []CommandActivitySpan{}
	}
	return literaljson.Marshal(value)
}

// CommandActivitySpan
type CommandActivitySpan struct {
	SourceRef string `json:"source_ref"`
	StartByte int    `json:"start_byte"`
	EndByte   int    `json:"end_byte"`
}

// CommandActivityStep
type CommandActivityStep struct {
	ID          string               `json:"id"`
	Command     string               `json:"command"`
	Count       int                  `json:"count"`
	Running     int                  `json:"running"`
	Waiting     int                  `json:"waiting"`
	Failed      int                  `json:"failed"`
	Refused     int                  `json:"refused"`
	Interrupted int                  `json:"interrupted"`
	State       CommandActivityState `json:"state"`
	Outcome     string               `json:"outcome"`
}

// CommandDatabaseReads What each completed statement of a sqlite3 execution read, and the record changes the execution asked for. Absent when it was not recorded; empty when no statement completed.
type CommandDatabaseReads struct {
	Statements []CommandDatabaseStatement `json:"statements"`
	// Later statements left out at the receipt's size ceiling.
	Omitted int `json:"omitted,omitempty"`
	// Record changes that a commit of the execution asked for, one entry for each operation. A refused commit counts, a transaction that was rolled back does not.
	Writes []CommandDatabaseWrite `json:"writes,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CommandDatabaseReads) MarshalJSON() ([]byte, error) {
	type wire CommandDatabaseReads
	value := wire(v)
	if value.Statements == nil {
		value.Statements = []CommandDatabaseStatement{}
	}
	return literaljson.Marshal(value)
}

// CommandDatabaseStatement
type CommandDatabaseStatement struct {
	Index int `json:"index"`
	// Host record relations the statement read, in name order.
	Relations []string `json:"relations,omitempty"`
	// The statement also read a table that is not a record relation.
	OtherTables bool `json:"other_tables,omitempty"`
	// The rows are not the rows of one relation read once, as in an aggregate, a DISTINCT, a compound query or a join.
	Reshaped bool `json:"reshaped,omitempty"`
	// The query has a LIMIT on the rows it delivers.
	Limited bool `json:"limited,omitempty"`
	// Relations that can be cited but whose rows earned no credit here.
	Uncredited []CommandRelationGap `json:"uncredited,omitempty"`
	// Evidence the statement could not read. Its rows are then not all there are.
	Missing []CommandRelationGap `json:"missing,omitempty"`
	// The output limit left out rows.
	OutputCut bool `json:"output_cut,omitempty"`
	// Rows delivered.
	Rows int `json:"rows"`
	// Sums of a counting relation by its level. Absent unless every row counts its whole scope.
	Totals map[string]int64 `json:"totals,omitempty"`
}

// CommandDatabaseWrite
type CommandDatabaseWrite struct {
	// Declared operation on a record relation, such as plan.insert.
	Operation string `json:"operation"`
	// Rows the operation was asked for.
	Rows int `json:"rows"`
}

// CommandExecutionOutput
type CommandExecutionOutput struct {
	Stream string `json:"stream"`
	// Retained output handle owned by the program receipt.
	Ref       string `json:"ref"`
	SizeBytes int64  `json:"size_bytes"`
	// The stream reached its end; false is a retained prefix.
	Complete bool `json:"complete"`
	Redacted bool `json:"redacted"`
	// Leading screened bytes of the retained stream as UTF-8. Never the authoritative body.
	Preview          string `json:"preview"`
	PreviewTruncated bool   `json:"preview_truncated"`
	// Last screened whole lines, at most six, when the preview does not reach the end; empty otherwise. Never the authoritative body.
	TailPreview string `json:"tail_preview"`
	// Lines in the complete stream. Absent while capture is incomplete.
	LineCount *int64 `json:"line_count,omitempty"`
}

// CommandExecutionReceipt Host dynamic execution. It has no assistant message or model tool-call identity.
type CommandExecutionReceipt struct {
	ID        string `json:"id"`
	ProgramID string `json:"program_id"`
	// Host syntax node identity within its program.
	NodeID                          string   `json:"node_id"`
	ParentExecutionID               string   `json:"parent_execution_id"`
	Owner                           string   `json:"owner"`
	Lifecycle                       string   `json:"lifecycle"`
	DefinitionDigest                string   `json:"definition_digest"`
	ArgumentsRepresentation         string   `json:"arguments_representation,omitempty"`
	ArgumentsDigest                 string   `json:"arguments_digest"`
	ReviewedArgumentsRepresentation string   `json:"reviewed_arguments_representation,omitempty"`
	ReviewedArgumentsDigest         string   `json:"reviewed_arguments_digest,omitempty"`
	ReviewedArgumentsRef            string   `json:"reviewed_arguments_ref,omitempty"`
	NativeCommand                   string   `json:"native_command,omitempty"`
	EffectMode                      string   `json:"effect_mode,omitempty"`
	EffectClasses                   []string `json:"effect_classes,omitempty"`
	ArgumentsRef                    string   `json:"arguments_ref"`
	// Compact display only. Not authority or replay input.
	Command string                `json:"command"`
	State   CommandExecutionState `json:"state"`
	// Durable before-owner marker; host loss can precede actual invocation.
	OwnerStarted bool `json:"owner_started"`
	// Actual invocation observed by the admission caller. Absence after a start marker is unknown.
	OwnerInvoked        bool   `json:"owner_invoked"`
	StatusCode          *int   `json:"status_code,omitempty"`
	StopCode            string `json:"stop_code,omitempty"`
	HostStopCode        string `json:"host_stop_code,omitempty"`
	Complete            bool   `json:"complete"`
	PublicationEligible bool   `json:"publication_eligible"`
	OutputPublishable   bool   `json:"output_publishable"`
	EffectCertainty     string `json:"effect_certainty"`
	EvidenceKind        string `json:"evidence_kind,omitempty"`
	EvidenceRef         string `json:"evidence_ref,omitempty"`
	OwnerRef            string `json:"owner_ref,omitempty"`
	RecoveryRef         string `json:"recovery_ref,omitempty"`
	HeldVersionID       string `json:"held_version_id,omitempty"`
	AcceptedRevision    string `json:"accepted_revision,omitempty"`
	PublishedRevision   string `json:"published_revision,omitempty"`
	DetailRef           string `json:"detail_ref"`
	ApprovalRef         string `json:"approval_ref,omitempty"`
	// Host background job this child started, for the existing background process views.
	JobHandle string `json:"job_handle,omitempty"`
	// Latest retained stdout and stderr of this child, each with a bounded screened preview. Absent streams retained nothing.
	Outputs          []CommandExecutionOutput   `json:"outputs,omitempty"`
	RevisionConflict *CommandRevisionConflict   `json:"revision_conflict,omitempty"`
	Transport        *CommandExecutionTransport `json:"transport,omitempty"`
	DatabaseReads    *CommandDatabaseReads      `json:"database_reads,omitempty"`
}

// CommandExecutionTransport Host-evidenced transport mediation summary and verified per-attempt outcomes for a network Git execution.
type CommandExecutionTransport struct {
	Cause        string                             `json:"cause"`
	Stage        string                             `json:"stage,omitempty"`
	Destination  string                             `json:"destination,omitempty"`
	Host         string                             `json:"host,omitempty"`
	Port         int                                `json:"port,omitempty"`
	PolicyReason string                             `json:"policy_reason,omitempty"`
	ErrorClass   string                             `json:"error_class,omitempty"`
	Attempts     []CommandExecutionTransportAttempt `json:"attempts,omitempty"`
}

// CommandExecutionTransportAttempt
type CommandExecutionTransportAttempt struct {
	Ordinal      int    `json:"ordinal"`
	Destination  string `json:"destination,omitempty"`
	Host         string `json:"host,omitempty"`
	Port         int    `json:"port,omitempty"`
	Stage        string `json:"stage"`
	Outcome      string `json:"outcome"`
	ReplyCode    int    `json:"reply_code"`
	PolicyReason string `json:"policy_reason,omitempty"`
	ErrorClass   string `json:"error_class,omitempty"`
}

// CommandFolderCoverage
type CommandFolderCoverage struct {
	// The covered folder's host path. A slash alone with unconfined coverage denotes all folders outside the project.
	Folder            string                 `json:"folder"`
	Coverage          SourceWindowCoverage   `json:"coverage"`
	Reason            SourceWindowGapReason  `json:"reason,omitempty"`
	Boundaries        []SourceWindowBoundary `json:"boundaries,omitempty"`
	OmittedBoundaries int                    `json:"omitted_boundaries,omitempty"`
}

// CommandInvokeContext Structured invocation coordinates. The host resolves and verifies these against machine state; a Den boolean is never authority.
type CommandInvokeContext struct {
	RootID           string `json:"root_id,omitempty"`
	Path             string `json:"path,omitempty"`
	DocumentRevision int    `json:"document_revision,omitempty"`
	StartLine        int    `json:"start_line,omitempty"`
	EndLine          int    `json:"end_line,omitempty"`
	Symbol           string `json:"symbol,omitempty"`
	FindingID        string `json:"finding_id,omitempty"`
	// Human instruction for editor actions declaring an instruction target. Prompt content only; it never widens the preset boundary.
	Instruction string `json:"instruction,omitempty"`
}

// CommandInvokeError
type CommandInvokeError struct {
	Code    ApiErrorCode `json:"code"`
	Message string       `json:"message"`
}

// CommandInvokeRequest
type CommandInvokeRequest struct {
	// Idempotency receipt; a UUID minted by the caller. An exact retry replays the stored response verbatim; reusing this id for a different invocation returns 409 idempotency_conflict.
	OperationID string `json:"operation_id"`
	// The frame the caller resolved the command from.
	FrameRevision string                `json:"frame_revision"`
	Context       *CommandInvokeContext `json:"context,omitempty"`
	// Values for the command's declared input schema.
	Args map[string]any `json:"args,omitempty"`
}

// CommandInvokeResponse
type CommandInvokeResponse struct {
	Status string `json:"status"`
	// The frame the host executed against.
	FrameRevision string           `json:"frame_revision"`
	UIEffect      *CommandUIEffect `json:"ui_effect,omitempty"`
	// The user message an accepted editor action submitted.
	MessageID string `json:"message_id,omitempty"`
	// Run id for accepted workflow starts.
	WorkflowRunID string `json:"workflow_run_id,omitempty"`
	// Tool result text for completed MCP tool calls.
	Output string              `json:"output,omitempty"`
	Error  *CommandInvokeError `json:"error,omitempty"`
}

// CommandMessageRead
type CommandMessageRead struct {
	WorkerID string `json:"worker_id"`
	Seq      int64  `json:"seq"`
	// Whether the message body arrived whole, was cut, or had text replaced by a screening notice.
	State string `json:"state"`
	// Command that reads this one message whole. Present when the body was cut and fits one result.
	ReadCommand string `json:"read_command,omitempty"`
}

// CommandMessageReads Unread worker messages in the delivered stdout. A message counts as read once a model answers a request that still carries this stdout unchanged.
type CommandMessageReads struct {
	// SHA-256 of the stdout text delivered with this result.
	StdoutDigest string               `json:"stdout_digest"`
	Messages     []CommandMessageRead `json:"messages"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CommandMessageReads) MarshalJSON() ([]byte, error) {
	type wire CommandMessageReads
	value := wire(v)
	if value.Messages == nil {
		value.Messages = []CommandMessageRead{}
	}
	return literaljson.Marshal(value)
}

// CommandObservationStatus
type CommandObservationStatus struct {
	Settling bool                    `json:"settling"`
	Coverage []CommandFolderCoverage `json:"coverage"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CommandObservationStatus) MarshalJSON() ([]byte, error) {
	type wire CommandObservationStatus
	value := wire(v)
	if value.Coverage == nil {
		value.Coverage = []CommandFolderCoverage{}
	}
	return literaljson.Marshal(value)
}

// CommandProgramNode
type CommandProgramNode struct {
	// Host syntax node identity within its program.
	ID string `json:"id"`
	// Captured syntax unit identity within its program.
	SourceUnitID string `json:"source_unit_id"`
	StartByte    int64  `json:"start_byte"`
	EndByte      int64  `json:"end_byte"`
	Line         int    `json:"line"`
	Column       int    `json:"column"`
	State        string `json:"state"`
}

// CommandProgramOutputLimit Capture or delivery limit. Execution status and completed effects retain their original outcomes; saved bytes form an incomplete prefix.
type CommandProgramOutputLimit struct {
	Code     string `json:"code"`
	LimitID  string `json:"limit_id"`
	Maximum  int64  `json:"maximum"`
	Observed int64  `json:"observed"`
}

// CommandProgramOutputWindow
type CommandProgramOutputWindow struct {
	Stream string `json:"stream"`
	Ref    string `json:"ref"`
	// Session output address of the retained stream copy.
	OutputPath string `json:"output_path"`
	// Bytes in the saved stream. For an incomplete stream the final total is unknown.
	TotalBytes int64 `json:"total_bytes"`
	// Lines in the saved stream. For an incomplete stream the final total is unknown.
	TotalLines        int                        `json:"total_lines"`
	Complete          bool                       `json:"complete"`
	Truncated         bool                       `json:"truncated"`
	HeadEndByte       int64                      `json:"head_end_byte"`
	HeadEndLine       int                        `json:"head_end_line"`
	TailStartByte     int64                      `json:"tail_start_byte"`
	TailStartLine     int                        `json:"tail_start_line"`
	OmittedBytes      int64                      `json:"omitted_bytes"`
	OmittedLines      int                        `json:"omitted_lines"`
	InlineBudgetBytes int                        `json:"inline_budget_bytes"`
	Limit             *CommandProgramOutputLimit `json:"limit,omitempty"`
}

// CommandProgramReceipt
type CommandProgramReceipt struct {
	ID              string              `json:"id"`
	ParentReceiptID string              `json:"parent_receipt_id"`
	LanguageVersion int                 `json:"language_version"`
	CatalogDigest   string              `json:"catalog_digest"`
	SourceDigest    string              `json:"source_digest"`
	SourceRef       string              `json:"source_ref"`
	State           CommandProgramState `json:"state"`
	StatusCode      *int                `json:"status_code,omitempty"`
	StopCode        string              `json:"stop_code,omitempty"`
	DetailRef       string              `json:"detail_ref"`
	StartedAt       time.Time           `json:"started_at"`
	SettledAt       *time.Time          `json:"settled_at,omitempty"`
	// Whole-program structural activities with complete repetition and outcome counts. Receipt paging does not change these rows.
	Activities []CommandActivity `json:"activities,omitempty"`
	// Monotonic receipt trace revision for live snapshot reconciliation.
	ActivityRevision int64 `json:"activity_revision,omitempty"`
	// Model delivery windows and full retained stream references. Window positions refer to the screened stream; omitted bytes are not delivered evidence.
	Outputs      []CommandProgramOutputWindow `json:"outputs,omitempty"`
	MessageReads *CommandMessageReads         `json:"message_reads,omitempty"`
}

// CommandProgramReceiptPage
type CommandProgramReceiptPage struct {
	Program    CommandProgramReceipt     `json:"program"`
	Executions []CommandExecutionReceipt `json:"executions"`
	// Known static nodes only; never speculative future loop iterations.
	Nodes []CommandProgramNode `json:"nodes"`
	// Host-composed work for this bounded execution page, in first-touch order. Supporting operations retain their execution identities.
	Activities        []CommandActivity `json:"activities,omitempty"`
	ExecutionsOmitted int               `json:"executions_omitted"`
	NodesOmitted      int               `json:"nodes_omitted"`
	NextCursor        string            `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CommandProgramReceiptPage) MarshalJSON() ([]byte, error) {
	type wire CommandProgramReceiptPage
	value := wire(v)
	if value.Executions == nil {
		value.Executions = []CommandExecutionReceipt{}
	}
	if value.Nodes == nil {
		value.Nodes = []CommandProgramNode{}
	}
	return literaljson.Marshal(value)
}

// CommandReceiptDocumentPage
type CommandReceiptDocumentPage struct {
	// Snapshot these rows belong to.
	Revision  string `json:"revision"`
	TotalRows int    `json:"total_rows"`
	// True when no scoped program is still running or waiting, so the revision is final.
	Settled bool `json:"settled"`
	Offset  int  `json:"offset"`
	// Row just past this window; total_rows at the end of the document.
	EndOffset int `json:"end_offset"`
	// True when this window reaches the end of the document.
	Complete bool                `json:"complete"`
	Rows     []CommandReceiptRow `json:"rows"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CommandReceiptDocumentPage) MarshalJSON() ([]byte, error) {
	type wire CommandReceiptDocumentPage
	value := wire(v)
	if value.Rows == nil {
		value.Rows = []CommandReceiptRow{}
	}
	return literaljson.Marshal(value)
}

// CommandReceiptMatch
type CommandReceiptMatch struct {
	Row int `json:"row"`
	// Rune offset of the match within its row.
	Column int `json:"column"`
	// Match length in runes.
	Length int `json:"length"`
}

// CommandReceiptRow
type CommandReceiptRow struct {
	Index int `json:"index"`
	// One JSON record without its line break. type is program, execution, node or credited. A program record holds program, progress when recorded, activity for an activity scope, execution_count, node_count and credited_count. An execution record holds program_id, activity_id for an activity scope, and execution. A node record holds program_id and node. A credited record holds program_id and one credited range.
	Text string `json:"text"`
}

// CommandReceiptSearchPage
type CommandReceiptSearchPage struct {
	Matches []CommandReceiptMatch `json:"matches"`
	// Opaque cursor for the next search page; absent when the search reached the end of the document.
	NextCursor string `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CommandReceiptSearchPage) MarshalJSON() ([]byte, error) {
	type wire CommandReceiptSearchPage
	value := wire(v)
	if value.Matches == nil {
		value.Matches = []CommandReceiptMatch{}
	}
	return literaljson.Marshal(value)
}

// CommandRelationGap
type CommandRelationGap struct {
	Relation string `json:"relation"`
	Reason   string `json:"reason"`
	// How much is missing; absent when the source does not know.
	Count int64 `json:"count,omitempty"`
}

// CommandRevisionConflict Typed stale-destination fact from the destination owner. A conflict requires fresh preparation; it is never refreshed or replayed.
type CommandRevisionConflict struct {
	Path             string `json:"path"`
	ExpectedRevision string `json:"expected_revision"`
	ObservedRevision string `json:"observed_revision"`
}

// CommandUIEffect Closed typed UI effect returned by host-validated presentation actions.
type CommandUIEffect struct {
	Kind        string `json:"kind"`
	Text        string `json:"text,omitempty"`
	Destination string `json:"destination,omitempty"`
	URL         string `json:"url,omitempty"`
}

// CommitComparisonSource
type CommitComparisonSource struct {
	Kind                string                `json:"kind"`
	RootID              string                `json:"root_id"`
	Path                string                `json:"path"`
	BeforePath          string                `json:"before_path,omitempty"`
	BeforeBlobOID       string                `json:"before_blob_oid,omitempty"`
	ExpectedHead        *string               `json:"expected_head,omitempty"`
	ExpectedAfterSHA256 *string               `json:"expected_after_sha256,omitempty"`
	WorktreeID          string                `json:"worktree_id,omitempty"`
	Stage               CommitComparisonStage `json:"stage,omitempty"`
}

// CompactedChunkMeta
type CompactedChunkMeta struct {
	OriginalTokens  int       `json:"original_tokens"`
	CompactedTokens int       `json:"compacted_tokens"`
	Kind            string    `json:"kind"`
	Strategy        string    `json:"strategy"`
	CompactedAt     time.Time `json:"compacted_at"`
}

// CompleteManagedSecretRevealRequest Challenge-bound native user-presence proof. The signature covers the challenge payload plus the authenticator identifier; the ordinary API bearer is never sufficient to reveal a value.
type CompleteManagedSecretRevealRequest struct {
	Authenticator PresenceAuthenticator `json:"authenticator"`
	// Base64url without padding Ed25519 signature from the installed desktop shell.
	Signature string `json:"signature"`
}

// CompletionReportAsk The one decision a report asks of its reader, written for someone who has never seen the work.
type CompletionReportAsk struct {
	// What the reader is asked to decide or approve.
	Do     string                    `json:"do"`
	Effort CompletionReportAskEffort `json:"effort"`
	// The consequence that makes the ask worth the reader's time.
	Why string `json:"why,omitempty"`
}

// CompletionReportDefect One document requirement a stored run report failed.
type CompletionReportDefect struct {
	Code CompletionReportDefectCode `json:"code"`
	// What the check found, as it told the coordinator.
	Reason string `json:"reason"`
	// A sample of what the reason is about, such as claim ids or scanner groups.
	Subjects []string `json:"subjects,omitempty"`
	// How many subjects there are; larger than the sample when it was capped.
	Count int `json:"count,omitempty"`
}

// CompletionReportFinding One assessed conclusion a report states: what it is, how it grades, what it means if nothing is done, and what to do about it.
type CompletionReportFinding struct {
	// Stable reference a reader can quote; shared with a verdict claim when the finding was adjudicated.
	ID string `json:"id,omitempty"`
	// The finding in one line, in plain language.
	Title string `json:"title"`
	// Severity in the subject's own vocabulary; ranked labels take a tone, unranked ones render plainly.
	Severity string `json:"severity,omitempty"`
	// Where the finding stands, in the subject's own word.
	Status string `json:"status,omitempty"`
	// What it means if nothing is done.
	Impact string `json:"impact,omitempty"`
	// What to do about it.
	Action      string                             `json:"action,omitempty"`
	Where       []CompletionReportFindingLocation  `json:"where,omitempty"`
	Disposition CompletionReportFindingDisposition `json:"disposition,omitempty"`
	// Answers to the workflow's declared rating questions, keyed by question id. Absent when a claim with the same id carries them.
	Answers map[string]string `json:"answers,omitempty"`
	// Scanner groups of the run's inventory this finding assesses.
	ScanGroupIds []string `json:"scan_group_ids,omitempty"`
}

// CompletionReportFindingLocation Where a finding lives — an evidence handle, a place, or both.
type CompletionReportFindingLocation struct {
	Handle string `json:"handle,omitempty"`
	Path   string `json:"path,omitempty"`
	Line   int    `json:"line,omitempty"`
	// Last line of an inclusive range starting at line. Absent for a single line.
	EndLine int `json:"end_line,omitempty"`
}

// CompletionReportMeta Identity of a grounded completion report. Present on every message of kind completion_report. Only a run-scoped completion from a workflow with enabled reports can produce a PDF; session and phase completions are ordinary replies without document downloads.
type CompletionReportMeta struct {
	Scope CompletionReportScope `json:"scope"`
	// Coordinator surface that delivered the report (its exit class is report).
	SurfaceID string `json:"surface_id,omitempty"`
	// Workflow phase that produced the report; empty at session scope.
	Phase string `json:"phase,omitempty"`
	// One sentence stating the report's conclusion, authored with the report. The rendered document leads with it; absent, the document leads with its title.
	Headline string `json:"headline,omitempty"`
	// The report's assessment in plain language, written for a reader who will not open the detail behind it.
	Summary string `json:"summary,omitempty"`
	// The assessed conclusions the report states, most severe first. These are the report's own findings, distinct from raw scanner rows.
	Findings []CompletionReportFinding `json:"findings,omitempty"`
	// Coverage gaps the report declares, one per entry: what was not checked, run, or reached. Rendered as a boxed list so a gap survives a reader who never reaches the closing paragraph.
	Limits []string                `json:"limits,omitempty"`
	Ask    *CompletionReportAsk    `json:"ask,omitempty"`
	Rating *CompletionReportRating `json:"rating,omitempty"`
	// Scanner groups the report accounts for without assessing them one by one, each with its reason.
	SetAsides []CompletionReportSetAside `json:"set_asides,omitempty"`
	// Run scope only. The document requirements this report still failed when its repairs ran out and the host stored it as drafted, one per failing requirement. Absent on a report the host accepted; a report that carries defects ends its run as not accepted.
	Defects []CompletionReportDefect `json:"defects,omitempty"`
	// Host-authored bounded verification summary captured at closeout. Persisted once on the completion message so reload reads the historical snapshot.
	VerificationSummary *CompletionReportVerificationSummary `json:"verification_summary,omitempty"`
}

// CompletionReportRating The report's own answer to the workflow's rating question, made from all the run's work: one declared level and the reason for it.
type CompletionReportRating struct {
	// A level label the workflow's brief declares.
	Level string `json:"level"`
	// One line saying what decided the level.
	Why string `json:"why"`
}

// CompletionReportRequestedCheck Primary declared verification objective for the closeout.
type CompletionReportRequestedCheck struct {
	ObjectiveID string               `json:"objective_id"`
	Subject     string               `json:"subject"`
	Version     string               `json:"version,omitempty"`
	Assertion   string               `json:"assertion,omitempty"`
	Selector    string               `json:"selector,omitempty"`
	Expected    string               `json:"expected,omitempty"`
	Decision    VerificationDecision `json:"decision"`
	Reason      string               `json:"reason,omitempty"`
}

// CompletionReportSetAside Scanner groups accounted for together: named by id, or selected as every group one scanner reported entirely inside the listed path globs.
type CompletionReportSetAside struct {
	ScanGroupIds []string `json:"scan_group_ids,omitempty"`
	Scanner      string   `json:"scanner,omitempty"`
	Paths        []string `json:"paths,omitempty"`
	// Why these groups need no assessment of their own.
	Reason string `json:"reason"`
}

// CompletionReportVerificationAttempt One host-observed verification attempt or check observation.
type CompletionReportVerificationAttempt struct {
	CheckRef string `json:"check_ref"`
	// Host tool-call identifier in the session transcript when this attempt originated from an inspectable tool call; absent otherwise.
	ToolCallID         string                      `json:"tool_call_id,omitempty"`
	DisplayName        string                      `json:"display_name"`
	ObjectiveID        string                      `json:"objective_id,omitempty"`
	Subject            string                      `json:"subject,omitempty"`
	ObservedVersion    string                      `json:"observed_version,omitempty"`
	ObjectiveDecision  VerificationDecision        `json:"objective_decision,omitempty"`
	RunDisposition     VerificationRunDisposition  `json:"run_disposition"`
	ExecutionState     VerificationExecutionState  `json:"execution_state"`
	ObservedVerdict    VerificationObservedVerdict `json:"observed_verdict,omitempty"`
	ExitCode           *int                        `json:"exit_code,omitempty"`
	AssertionSatisfied *bool                       `json:"assertion_satisfied,omitempty"`
	SourceMatch        VerificationSourceMatch     `json:"source_match,omitempty"`
	Coverage           VerificationCoverage        `json:"coverage"`
	PriorUserIntent    bool                        `json:"prior_user_intent,omitempty"`
	DetailRef          string                      `json:"detail_ref,omitempty"`
	StaleReason        string                      `json:"stale_reason,omitempty"`
	RefusalCode        string                      `json:"refusal_code,omitempty"`
}

// CompletionReportVerificationSummary Host-authored verification summary projected from progress objectives, durable verification settlements, and source-check evidence.
type CompletionReportVerificationSummary struct {
	RequestedCheck *CompletionReportRequestedCheck       `json:"requested_check,omitempty"`
	Attempts       []CompletionReportVerificationAttempt `json:"attempts"`
	OmittedCount   int                                   `json:"omitted_count"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CompletionReportVerificationSummary) MarshalJSON() ([]byte, error) {
	type wire CompletionReportVerificationSummary
	value := wire(v)
	if value.Attempts == nil {
		value.Attempts = []CompletionReportVerificationAttempt{}
	}
	return literaljson.Marshal(value)
}

// ComposeDecisionPhase
type ComposeDecisionPhase struct {
	ID      string   `json:"id"`
	Prompt  string   `json:"prompt"`
	Options []string `json:"options"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ComposeDecisionPhase) MarshalJSON() ([]byte, error) {
	type wire ComposeDecisionPhase
	value := wire(v)
	if value.Options == nil {
		value.Options = []string{}
	}
	return literaljson.Marshal(value)
}

// ComposeEffectiveSummary
type ComposeEffectiveSummary struct {
	Extends                  string                           `json:"extends,omitempty"`
	Phases                   []ComposePhaseSummary            `json:"phases"`
	PhasesRemovedFromParent  []string                         `json:"phases_removed_from_parent,omitempty"`
	PostureTransitions       []ComposePostureTransition       `json:"posture_transitions,omitempty"`
	ExecutionModeTransitions []ComposeExecutionModeTransition `json:"execution_mode_transitions,omitempty"`
	DefaultExecutionMode     string                           `json:"default_execution_mode,omitempty"`
	Feedback                 []ComposeFeedbackPhase           `json:"feedback_phases,omitempty"`
	Decisions                []ComposeDecisionPhase           `json:"decision_phases,omitempty"`
	GatesByPhase             map[string][]string              `json:"gates_by_phase,omitempty"`
	CoordinatorBrief         string                           `json:"coordinator_brief"`
	RequiresIsolation        bool                             `json:"requires_isolation,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ComposeEffectiveSummary) MarshalJSON() ([]byte, error) {
	type wire ComposeEffectiveSummary
	value := wire(v)
	if value.Phases == nil {
		value.Phases = []ComposePhaseSummary{}
	}
	return literaljson.Marshal(value)
}

// ComposeExecutionModeTransition
type ComposeExecutionModeTransition struct {
	Phase string `json:"phase"`
	Mode  string `json:"mode"`
}

// ComposeFeedbackPhase
type ComposeFeedbackPhase struct {
	ID     string `json:"id"`
	Prompt string `json:"prompt"`
}

// ComposeFromTemplateRequest
type ComposeFromTemplateRequest struct {
	TemplateID string         `json:"template_id"`
	Params     map[string]any `json:"params"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ComposeFromTemplateRequest) MarshalJSON() ([]byte, error) {
	type wire ComposeFromTemplateRequest
	value := wire(v)
	if value.Params == nil {
		value.Params = map[string]any{}
	}
	return literaljson.Marshal(value)
}

// ComposePhaseOnEnter
type ComposePhaseOnEnter struct {
	SetPosture       string `json:"set_posture,omitempty"`
	SetExecutionMode string `json:"set_execution_mode,omitempty"`
}

// ComposePhaseSummary
type ComposePhaseSummary struct {
	ID           string               `json:"id"`
	CompleteWhen string               `json:"complete_when,omitempty"`
	Next         string               `json:"next,omitempty"`
	OnEnter      *ComposePhaseOnEnter `json:"on_enter,omitempty"`
	Gates        []string             `json:"gates,omitempty"`
}

// ComposePostureTransition
type ComposePostureTransition struct {
	Phase   string `json:"phase"`
	Posture string `json:"posture"`
}

// ComposeValidationDetails The `details` of a `workflow_validation_failed` error.
type ComposeValidationDetails struct {
	Errors []ComposeValidationError `json:"errors"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ComposeValidationDetails) MarshalJSON() ([]byte, error) {
	type wire ComposeValidationDetails
	value := wire(v)
	if value.Errors == nil {
		value.Errors = []ComposeValidationError{}
	}
	return literaljson.Marshal(value)
}

// ComposeValidationError
type ComposeValidationError struct {
	// Catalog file the diagnostic is about; `field` is relative to it. Absent for a request body.
	Path        string `json:"path,omitempty"`
	Field       string `json:"field"`
	Code        string `json:"code"`
	Message     string `json:"message"`
	Replacement string `json:"replacement,omitempty"`
}

// ComposeWorkflowResponse
type ComposeWorkflowResponse struct {
	Summary          WorkflowSummary         `json:"summary"`
	EffectiveYAML    string                  `json:"effective_yaml"`
	EffectiveSummary ComposeEffectiveSummary `json:"effective_summary"`
}

// ContentApplyHunk
type ContentApplyHunk struct {
	ID     string `json:"id"`
	Path   string `json:"path"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// ContentApplyPayload
type ContentApplyPayload struct {
	Tool       string  `json:"tool"`
	ToolCallID string  `json:"tool_call_id,omitempty"`
	Path       string  `json:"path"`
	Before     *string `json:"before,omitempty"`
	After      string  `json:"after"`
	// Name of the workflow whose content review asks. Absent when a review rule asks.
	Workflow string `json:"workflow,omitempty"`
	// Immutable host-authored selectable edits. Hunk ids are the only client-selectable input to partial composition. Empty exactly when uncompared is present.
	Hunks      []ContentApplyHunk      `json:"hunks"`
	Uncompared *ContentApplyUncompared `json:"uncompared,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ContentApplyPayload) MarshalJSON() ([]byte, error) {
	type wire ContentApplyPayload
	value := wire(v)
	if value.Hunks == nil {
		value.Hunks = []ContentApplyHunk{}
	}
	return literaljson.Marshal(value)
}

// ContentApplyUncompared A change that is decided as a whole, because its content has no comparison: too_large when either version exceeds the size of a comparison, not_text when the content is not plain text, same_text when only the encoding or the line endings change.
type ContentApplyUncompared struct {
	Reason ContentApplyUncomparedReason `json:"reason"`
	// Size of the present file; absent when the change creates it.
	BeforeBytes *int64 `json:"before_bytes,omitempty"`
	AfterBytes  int64  `json:"after_bytes"`
}

// ContentReviewRule
type ContentReviewRule struct {
	Tool   string `json:"tool,omitempty"`
	Path   string `json:"path"`
	Reason string `json:"reason,omitempty"`
	// Optional pause on this rule. While this instant is in the future, edits matching the rule apply without content review; afterwards the rule asks again.
	DisabledUntilAt *time.Time `json:"disabled_until_at,omitempty"`
}

// ContentReviewSkip
type ContentReviewSkip struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

// ContinuationNotice
type ContinuationNotice struct {
	BootID         string            `json:"boot_id,omitempty"`
	SessionID      string            `json:"session_id"`
	Revision       int64             `json:"revision"`
	ContinuationID string            `json:"continuation_id,omitempty"`
	HostError      *SessionHostError `json:"host_error,omitempty"`
}

// ContributionAgentColors Theme-authored color family for agent chats. Den gives each chat a lightness step around one muted hue and enforces display contrast.
type ContributionAgentColors struct {
	Main          string  `json:"main"`
	LightnessStep float64 `json:"lightness_step"`
	Chroma        float64 `json:"chroma"`
}

// ContributionBindingDefault One resolved default chord per platform, scope, and chord identity. A missing active id means equal-provenance candidates deactivated each other.
type ContributionBindingDefault struct {
	Platform   string   `json:"platform"`
	Scope      string   `json:"scope"`
	Chord      string   `json:"chord"`
	Active     string   `json:"active,omitempty"`
	Candidates []string `json:"candidates"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ContributionBindingDefault) MarshalJSON() ([]byte, error) {
	type wire ContributionBindingDefault
	value := wire(v)
	if value.Candidates == nil {
		value.Candidates = []string{}
	}
	return literaljson.Marshal(value)
}

// ContributionChoice
type ContributionChoice struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

// ContributionChoiceRequest
type ContributionChoiceRequest struct {
	FrameRevision string         `json:"frame_revision"`
	Answers       map[string]any `json:"answers,omitempty"`
}

// ContributionChoiceResponse
type ContributionChoiceResponse struct {
	FrameRevision string               `json:"frame_revision"`
	Provider      string               `json:"provider"`
	Choices       []ContributionChoice `json:"choices"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ContributionChoiceResponse) MarshalJSON() ([]byte, error) {
	type wire ContributionChoiceResponse
	value := wire(v)
	if value.Choices == nil {
		value.Choices = []ContributionChoice{}
	}
	return literaljson.Marshal(value)
}

// ContributionChoiceSource
type ContributionChoiceSource struct {
	Requirement string            `json:"requirement"`
	Tool        string            `json:"tool"`
	Inputs      map[string]string `json:"inputs,omitempty"`
}

// ContributionCommand
type ContributionCommand struct {
	ID       string   `json:"id"`
	Provider string   `json:"provider"`
	Title    string   `json:"title"`
	Category string   `json:"category,omitempty"`
	Scope    string   `json:"scope,omitempty"`
	Keywords []string `json:"keywords,omitempty"`
	Icon     string   `json:"icon"`
	// Whether Crossbar offers this command. Absent means yes.
	Palette    *bool  `json:"palette,omitempty"`
	Executor   string `json:"executor"`
	Invocation string `json:"invocation"`
	ActionKind string `json:"action_kind"`
	// Stock Den handler id; present only for native_ui.
	HandlerID string `json:"handler_id,omitempty"`
	// Referenced editor-action contribution id.
	ActionRef       string                   `json:"action_ref,omitempty"`
	When            *ContributionCondition   `json:"when,omitempty"`
	Enablement      *ContributionCondition   `json:"enablement,omitempty"`
	Input           []ContributionInputField `json:"input,omitempty"`
	Interaction     *ContributionInteraction `json:"interaction,omitempty"`
	ResultTreatment string                   `json:"result_treatment"`
}

// ContributionCondition Structured predicate tree over the closed fact vocabulary. Exactly one of all, any, not, or fact is set per node.
type ContributionCondition struct {
	All  []ContributionCondition `json:"all,omitempty"`
	Any  []ContributionCondition `json:"any,omitempty"`
	Not  *ContributionCondition  `json:"not,omitempty"`
	Fact string                  `json:"fact,omitempty"`
	Is   string                  `json:"is,omitempty"`
}

// ContributionConfigurationProperty One declared setting with its effective value. `value` is desired state when present and the declared default otherwise.
type ContributionConfigurationProperty struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Description string `json:"description"`
	Default     any    `json:"default,omitempty"`
	// The value in force for this property.
	Value any `json:"value,omitempty"`
	// True when no desired-state value applied and `value` is the declaration's own default.
	IsDefault bool     `json:"is_default"`
	Scope     []string `json:"scope"`
	Enum      []string `json:"enum,omitempty"`
	Min       *float64 `json:"min,omitempty"`
	Max       *float64 `json:"max,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ContributionConfigurationProperty) MarshalJSON() ([]byte, error) {
	type wire ContributionConfigurationProperty
	value := wire(v)
	if value.Scope == nil {
		value.Scope = []string{}
	}
	return literaljson.Marshal(value)
}

// ContributionEditorAction
type ContributionEditorAction struct {
	ID             string             `json:"id"`
	Title          string             `json:"title"`
	TargetKind     string             `json:"target_kind"`
	TargetRequired bool               `json:"target_required,omitempty"`
	Preset         EditorActionPreset `json:"preset"`
	// True when the preset's boundary lets the action write; a read-only action answers in prose.
	Writes bool `json:"writes"`
}

// ContributionFrameResponse One complete projection of a captured contribution frame. Pure projection; never an independent source of truth.
type ContributionFrameResponse struct {
	FrameRevision   string                              `json:"frame_revision"`
	Commands        []ContributionCommand               `json:"commands"`
	Menus           []ContributionMenu                  `json:"menus"`
	Keybindings     []ContributionKeybinding            `json:"keybindings"`
	BindingDefaults []ContributionBindingDefault        `json:"binding_defaults"`
	EditorActions   []ContributionEditorAction          `json:"editor_actions"`
	Themes          []ContributionTheme                 `json:"themes"`
	Configuration   []ContributionConfigurationProperty `json:"configuration"`
	Requirements    []ContributionRequirement           `json:"requirements"`
	SearchSources   []ContributionSearchSource          `json:"search_sources"`
	Operations      []ContributionOperation             `json:"operations"`
	Notes           []ContributionNote                  `json:"notes"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ContributionFrameResponse) MarshalJSON() ([]byte, error) {
	type wire ContributionFrameResponse
	value := wire(v)
	if value.Commands == nil {
		value.Commands = []ContributionCommand{}
	}
	if value.Menus == nil {
		value.Menus = []ContributionMenu{}
	}
	if value.Keybindings == nil {
		value.Keybindings = []ContributionKeybinding{}
	}
	if value.BindingDefaults == nil {
		value.BindingDefaults = []ContributionBindingDefault{}
	}
	if value.EditorActions == nil {
		value.EditorActions = []ContributionEditorAction{}
	}
	if value.Themes == nil {
		value.Themes = []ContributionTheme{}
	}
	if value.Configuration == nil {
		value.Configuration = []ContributionConfigurationProperty{}
	}
	if value.Requirements == nil {
		value.Requirements = []ContributionRequirement{}
	}
	if value.SearchSources == nil {
		value.SearchSources = []ContributionSearchSource{}
	}
	if value.Operations == nil {
		value.Operations = []ContributionOperation{}
	}
	if value.Notes == nil {
		value.Notes = []ContributionNote{}
	}
	return literaljson.Marshal(value)
}

// ContributionIconNode One shape in a themed glyph, already validated against the host's closed element and attribute vocabularies. Den builds an element from this and sets each attribute individually — no authored string ever becomes markup, so there is no sanitizer to get wrong.
type ContributionIconNode struct {
	Tag string `json:"tag"`
	// Geometry attributes. Paint is currentColor or none.
	Attrs map[string]string `json:"attrs,omitempty"`
	// Non-empty only for a group.
	Children []ContributionIconNode `json:"children,omitempty"`
}

// ContributionIconStroke The theme's handwriting, applied to every stroked glyph including the ones it never redrew. Weight multiplies each slot's host-defined width, so the product's relative weights survive a restyle. Stroke never contributes to layout, so none of this can move anything.
type ContributionIconStroke struct {
	Weight float64 `json:"weight"`
	Cap    string  `json:"cap"`
	Join   string  `json:"join"`
}

// ContributionInputField
type ContributionInputField struct {
	ID          string   `json:"id"`
	Title       string   `json:"title,omitempty"`
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Values      []string `json:"values,omitempty"`
	Default     any      `json:"default,omitempty"`
	Min         *float64 `json:"min,omitempty"`
	Max         *float64 `json:"max,omitempty"`
}

// ContributionInteraction
type ContributionInteraction struct {
	Steps []ContributionInteractionStep `json:"steps"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ContributionInteraction) MarshalJSON() ([]byte, error) {
	type wire ContributionInteraction
	value := wire(v)
	if value.Steps == nil {
		value.Steps = []ContributionInteractionStep{}
	}
	return literaljson.Marshal(value)
}

// ContributionInteractionPredicate
type ContributionInteractionPredicate struct {
	Step string `json:"step"`
	Is   any    `json:"is"`
}

// ContributionInteractionStep
type ContributionInteractionStep struct {
	ID          string                            `json:"id"`
	Title       string                            `json:"title"`
	Description string                            `json:"description,omitempty"`
	Kind        string                            `json:"kind"`
	Required    bool                              `json:"required,omitempty"`
	Values      []ContributionChoice              `json:"values,omitempty"`
	Min         *float64                          `json:"min,omitempty"`
	Max         *float64                          `json:"max,omitempty"`
	Multiple    bool                              `json:"multiple,omitempty"`
	Source      *ContributionChoiceSource         `json:"source,omitempty"`
	If          *ContributionInteractionPredicate `json:"if,omitempty"`
}

// ContributionKeybinding
type ContributionKeybinding struct {
	ID           string                 `json:"id"`
	Command      string                 `json:"command"`
	Scope        string                 `json:"scope"`
	AllowInInput bool                   `json:"allow_in_input,omitempty"`
	Bindings     map[string][]string    `json:"bindings"`
	When         *ContributionCondition `json:"when,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ContributionKeybinding) MarshalJSON() ([]byte, error) {
	type wire ContributionKeybinding
	value := wire(v)
	if value.Bindings == nil {
		value.Bindings = map[string][]string{}
	}
	return literaljson.Marshal(value)
}

// ContributionMenu
type ContributionMenu struct {
	ID      string                 `json:"id"`
	Slot    string                 `json:"slot"`
	Command string                 `json:"command"`
	Group   string                 `json:"group,omitempty"`
	Order   int                    `json:"order,omitempty"`
	Label   string                 `json:"label,omitempty"`
	When    *ContributionCondition `json:"when,omitempty"`
	// Condition the toggle reflects. With state_label the item reads state_label while it holds; without it the item carries a checkmark.
	State      *ContributionCondition `json:"state,omitempty"`
	StateLabel string                 `json:"state_label,omitempty"`
	// Title of a pull-out the item nests under. Items in one slot and group that share a title share the pull-out, ordered by order.
	Submenu string `json:"submenu,omitempty"`
}

// ContributionNote
type ContributionNote struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	UnitID  string `json:"unit_id,omitempty"`
	PackID  string `json:"pack_id,omitempty"`
}

// ContributionOperation
type ContributionOperation struct {
	ID              string                   `json:"id"`
	Provider        string                   `json:"provider"`
	Input           []ContributionInputField `json:"input,omitempty"`
	Output          []ContributionInputField `json:"output,omitempty"`
	ActionKind      string                   `json:"action_kind"`
	ActionRef       string                   `json:"action_ref,omitempty"`
	ResultTreatment string                   `json:"result_treatment"`
}

// ContributionRequirement One MCP requirement joined against the captured resource generation.
type ContributionRequirement struct {
	ID         string `json:"id"`
	ProviderID string `json:"provider_id"`
	Purpose    string `json:"purpose,omitempty"`
	Ready      bool   `json:"ready"`
	// provider_missing, provider_disabled, provider_not_ready, or tool_missing.
	Reason       string   `json:"reason,omitempty"`
	MissingTools []string `json:"missing_tools,omitempty"`
}

// ContributionSearchRequest
type ContributionSearchRequest struct {
	FrameRevision string `json:"frame_revision"`
	Query         string `json:"query"`
}

// ContributionSearchResponse
type ContributionSearchResponse struct {
	FrameRevision string                     `json:"frame_revision"`
	SourceID      string                     `json:"source_id"`
	Provider      string                     `json:"provider"`
	Results       []ContributionSearchResult `json:"results"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ContributionSearchResponse) MarshalJSON() ([]byte, error) {
	type wire ContributionSearchResponse
	value := wire(v)
	if value.Results == nil {
		value.Results = []ContributionSearchResult{}
	}
	return literaljson.Marshal(value)
}

// ContributionSearchResult
type ContributionSearchResult struct {
	ID          string         `json:"id"`
	Title       string         `json:"title"`
	Description string         `json:"description,omitempty"`
	Detail      string         `json:"detail,omitempty"`
	Kind        string         `json:"kind,omitempty"`
	Arguments   map[string]any `json:"arguments,omitempty"`
}

// ContributionSearchSource
type ContributionSearchSource struct {
	ID                string `json:"id"`
	Provider          string `json:"provider"`
	Label             string `json:"label"`
	Prefix            string `json:"prefix"`
	Requirement       string `json:"requirement"`
	Tool              string `json:"tool"`
	MinQueryLength    int    `json:"min_query_length"`
	MaxResults        int    `json:"max_results"`
	Ready             bool   `json:"ready"`
	DisabledReason    string `json:"disabled_reason,omitempty"`
	ActivationCommand string `json:"activation_command"`
}

// ContributionSyntaxStyle One compiled syntax scope. Colors are literal; the three flags are the complete typography surface of a theme.
type ContributionSyntaxStyle struct {
	Color     string `json:"color"`
	Italic    bool   `json:"italic,omitempty"`
	Bold      bool   `json:"bold,omitempty"`
	Underline bool   `json:"underline,omitempty"`
}

// ContributionTheme One compiled theme. Values are total — every base token and syntax scope resolved through host derivations and the scope fold. Den applies these, and generates window colors from the resolved palette recipe.
type ContributionTheme struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Appearance string `json:"appearance"`
	// Base-plane token id to literal color.
	Tokens map[string]string                  `json:"tokens"`
	Syntax map[string]ContributionSyntaxStyle `json:"syntax"`
	// Glyphs this theme overrides, keyed by host icon slot. Partial by design: an absent slot keeps the host glyph, because a glyph has no derivation. The host defines the frame — viewBox, rendered size, stroke weight, paint — so a themed glyph can never resize a control or carry its own color.
	Icons        map[string][]ContributionIconNode `json:"icons,omitempty"`
	IconStroke   ContributionIconStroke            `json:"icon_stroke"`
	WindowColors ContributionWindowColors          `json:"window_colors"`
	AgentColors  ContributionAgentColors           `json:"agent_colors"`
	// Whether the product logomark paints under this theme. A theme may quiet the mark; it can never substitute one, so this carries a visibility and never artwork. Hiding reserves the mark's box, so a theme swap does not relayout the window.
	Logomark string `json:"logomark"`
	// Pack id that declared this theme.
	Provider string `json:"provider,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ContributionTheme) MarshalJSON() ([]byte, error) {
	type wire ContributionTheme
	value := wire(v)
	if value.Tokens == nil {
		value.Tokens = map[string]string{}
	}
	if value.Syntax == nil {
		value.Syntax = map[string]ContributionSyntaxStyle{}
	}
	return literaljson.Marshal(value)
}

// ContributionWindowColors Theme-authored OKLCH color family for editor windows. Den samples this recipe by stable window identity and enforces display contrast.
type ContributionWindowColors struct {
	Main      string   `json:"main"`
	Anchors   []string `json:"anchors"`
	HueSpread float64  `json:"hue_spread"`
	ChromaMin float64  `json:"chroma_min"`
	ChromaMax float64  `json:"chroma_max"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ContributionWindowColors) MarshalJSON() ([]byte, error) {
	type wire ContributionWindowColors
	value := wire(v)
	if value.Anchors == nil {
		value.Anchors = []string{}
	}
	return literaljson.Marshal(value)
}

// CoordinatorLoopProgress
type CoordinatorLoopProgress struct {
	HostTurn bool `json:"host_turn,omitempty"`
	// 1-based index of the model turn now running.
	Iteration     int `json:"iteration,omitempty"`
	MaxIterations int `json:"max_iterations,omitempty"`
	// Tools-omitted closeout turn — reserved last iteration or early closeout (blocked loop, cancel, spend, timeout).
	ProseFinish bool   `json:"prose_finish,omitempty"`
	Surface     string `json:"surface,omitempty"`
	// Host-projected activity label from the coordinator surface catalog.
	ActivityLabel     string `json:"activity_label,omitempty"`
	Guarded           bool   `json:"guarded,omitempty"`
	ProvisionalHidden bool   `json:"provisional_hidden,omitempty"`
}

// CoordinatorNote What a worker told its coordinator while it kept working.
type CoordinatorNote struct {
	Text string `json:"text"`
	// The worker asks for an answer and goes on without it.
	NeedsReply bool `json:"needs_reply,omitempty"`
}

// CoordinatorRunContext
type CoordinatorRunContext struct {
	WorkflowID                   string                 `json:"workflow_id,omitempty"`
	WorkflowVersion              string                 `json:"workflow_version,omitempty"`
	RunID                        string                 `json:"run_id,omitempty"`
	RunStatus                    string                 `json:"run_status,omitempty"`
	CurrentPhase                 string                 `json:"current_phase,omitempty"`
	CoordinatorBrief             string                 `json:"coordinator_brief,omitempty"`
	FailedLeaves                 []string               `json:"failed_leaves,omitempty"`
	AllowedAgents                []string               `json:"allowed_agents,omitempty"`
	RequiresIsolation            bool                   `json:"requires_isolation,omitempty"`
	HasComposeDraft              bool                   `json:"has_compose_draft,omitempty"`
	PhaseExecutionMode           string                 `json:"phase_execution_mode,omitempty"`
	WorkflowDefaultExecutionMode string                 `json:"workflow_default_execution_mode,omitempty"`
	PendingFeedback              *PendingFeedback       `json:"pending_feedback,omitempty"`
	Request                      *WorkflowRequestState  `json:"request,omitempty"`
	FeedbackPhases               []ComposeFeedbackPhase `json:"feedback_phases,omitempty"`
	DecisionPhases               []ComposeDecisionPhase `json:"decision_phases,omitempty"`
	BatchPhase                   string                 `json:"batch_phase,omitempty"`
	BatchSeq                     int                    `json:"batch_seq,omitempty"`
	PhaseCoordinatorSurface      string                 `json:"phase_coordinator_surface,omitempty"`
	PhaseSurfaceTemplate         string                 `json:"phase_surface_template,omitempty"`
	PhaseModeRefs                []string               `json:"phase_mode_refs,omitempty"`
	WorkflowInvestigateEligible  *bool                  `json:"workflow_investigate_eligible,omitempty"`
	AdvanceWhenGateMet           string                 `json:"advance_when_gate_met,omitempty"`
	SurfaceProfile               string                 `json:"surface_profile,omitempty"`
	// The host holds the current phase until its obligations or topology legs settle; the coordinator only answers the person meanwhile.
	PhaseHostHeld bool `json:"phase_host_held,omitempty"`
}

// CopyProjectSourceRequest Same-root copy of one file or folder (recursive). Modes are preserved.
// An occupied destination is refused.
type CopyProjectSourceRequest struct {
	// Stable mutation identity; exact retries return the original result and conflicting reuse returns 409 idempotency_conflict.
	OperationID string `json:"operation_id"`
	// Attached root both paths must stay under; omitted uses the primary root
	RootID string `json:"root_id,omitempty"`
	// Worker workspace selector; always refused with 403 source_read_only.
	WorkspaceKey string `json:"workspace_key,omitempty"`
	// Existing root-relative path to copy
	From string `json:"from"`
	// Destination root-relative path in the same root; must not already exist
	To string `json:"to"`
}

// CostBreakdown
type CostBreakdown struct {
	CacheSavings     *CacheSavings `json:"cache_savings,omitempty"`
	EstimatedNanoUsd int64         `json:"estimated_nano_usd"`
	TokenTotals      TokenTotals   `json:"token_totals"`
	TaskCount        int           `json:"task_count,omitempty"`
}

// CostEvent
type CostEvent struct {
	Scope            CostScope     `json:"scope"`
	SessionID        string        `json:"session_id,omitempty"`
	EstimatedNanoUsd int64         `json:"estimated_nano_usd"`
	TokenTotals      TokenTotals   `json:"token_totals"`
	Coordinator      CostBreakdown `json:"coordinator"`
	Workers          CostBreakdown `json:"workers"`
	// Summarizer utility calls (compaction, curate, commit draft, and similar).
	Summarizer CostBreakdown `json:"summarizer"`
	// Background prompt-cache refresh calls during host-managed waits.
	CacheRefresh *CostBreakdown `json:"cache_refresh,omitempty"`
}

// CostPricingProvenance
type CostPricingProvenance struct {
	// Feed id, live, local, or unknown.
	Source string `json:"source"`
	// Newest source timestamp among this source's priced events.
	PricedAt *time.Time `json:"priced_at,omitempty"`
}

// CostSummary
type CostSummary struct {
	CacheSavings *CacheSavings `json:"cache_savings,omitempty"`
	Scope        CostScope     `json:"scope"`
	SessionID    string        `json:"session_id,omitempty"`
	ProjectID    string        `json:"project_id,omitempty"`
	// Estimated nano USD over the priced usage. Read it with estimate_coverage, which says whether it is the whole estimate, a lower bound, or nothing.
	EstimatedNanoUsd int64         `json:"estimated_nano_usd"`
	TokenTotals      TokenTotals   `json:"token_totals"`
	Coordinator      CostBreakdown `json:"coordinator"`
	Workers          CostBreakdown `json:"workers"`
	// Summarizer utility calls (compaction, curate, commit draft, and similar).
	Summarizer CostBreakdown `json:"summarizer"`
	// Background prompt-cache refresh calls during host-managed waits.
	CacheRefresh     *CostBreakdown       `json:"cache_refresh,omitempty"`
	EstimateCoverage CostEstimateCoverage `json:"estimate_coverage"`
	// Every pricing source represented in the estimate, sorted by source id.
	PricingProvenance []CostPricingProvenance `json:"pricing_provenance"`
	// Prompt + completion tokens whose individual price was unavailable. Known buckets from the same call remain in the USD subtotal. One of the two causes of a lower_bound coverage; under unpriced coverage it is every incurred token.
	UnpricedTokens int `json:"unpriced_tokens,omitempty"`
	// Provider calls with missing usage that the host could not measure, or with an incomplete provider usage report. Calls that never reached generation are voided and never counted; calls that produced content without a usage report are measured by the host instead (see host_measured_tokens). Non-zero means the token counts are incomplete.
	UnknownCalls int `json:"unknown_calls,omitempty"`
	// The unknown_calls subset on a provider that can bill for tokens. The other cause of a lower_bound coverage; the remainder ran on local inference, where an unreported call costs tokens off the counts but no money.
	UnknownChargedCalls int `json:"unknown_charged_calls,omitempty"`
	// Prompt + completion tokens the host counted itself for calls that ended without a provider usage report, the usual cause being a user interrupt mid-stream. Included in the totals and in estimated_nano_usd, and approximate: host tokenization, and no cache attribution.
	HostMeasuredTokens int `json:"host_measured_tokens,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CostSummary) MarshalJSON() ([]byte, error) {
	type wire CostSummary
	value := wire(v)
	if value.PricingProvenance == nil {
		value.PricingProvenance = []CostPricingProvenance{}
	}
	return literaljson.Marshal(value)
}

// CoverageAssessment
type CoverageAssessment struct {
	ID            string                           `json:"id"`
	Disposition   string                           `json:"disposition"`
	Reason        string                           `json:"reason"`
	Obligations   []string                         `json:"obligations,omitempty"`
	CitedEvidence []CitationGroundingCitedEvidence `json:"cited_evidence"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CoverageAssessment) MarshalJSON() ([]byte, error) {
	type wire CoverageAssessment
	value := wire(v)
	if value.CitedEvidence == nil {
		value.CitedEvidence = []CitationGroundingCitedEvidence{}
	}
	return literaljson.Marshal(value)
}

// CoverageReview
type CoverageReview struct {
	Revision    string               `json:"revision"`
	Assessments []CoverageAssessment `json:"assessments"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CoverageReview) MarshalJSON() ([]byte, error) {
	type wire CoverageReview
	value := wire(v)
	if value.Assessments == nil {
		value.Assessments = []CoverageAssessment{}
	}
	return literaljson.Marshal(value)
}

// CreateApprovalGrantRequest Deliberate Settings creation of one durable grant with scope project or device. Category socket_path takes socket_path; category host takes host_pattern. Execution cards and model tools cannot call this.
type CreateApprovalGrantRequest struct {
	Category ApprovalGrantCategory `json:"category"`
	Scope    ApprovalGrantScope    `json:"scope"`
	// Absolute path to an existing AF_UNIX socket on this device.
	SocketPath string `json:"socket_path,omitempty"`
	// A host or registrable-site pattern the host derived (for example `*.github.com`), optionally bound to one tunnel port (`*.github.com:443`). The host normalizes it through the same derivation an approval card uses; a pattern it would not mint is refused.
	HostPattern string `json:"host_pattern,omitempty"`
	// Required for project scope.
	ProjectID string `json:"project_id,omitempty"`
	// Optional expiry. Omitted, a project-scope grant expires 7 days after creation and a device-scope grant 30 days after.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// CreateBlueprintRequest
type CreateBlueprintRequest struct {
	Title string `json:"title"`
	// Optional project-relative path under the overlay blueprints/ directory
	Path             string `json:"path,omitempty"`
	SourceWorkflowID string `json:"source_workflow_id,omitempty"`
}

// CreateCatalogScannerRequest
type CreateCatalogScannerRequest struct {
	Source    string `json:"source"`
	CatalogID string `json:"catalog_id"`
}

// CreateComposerSecretRequest Protects selected draft bytes without storing them in composer state.
type CreateComposerSecretRequest struct {
	Name    string `json:"name"`
	Purpose string `json:"purpose,omitempty"`
	// Protected value redacted from request capture. The floor is the length the outbound screen can recognize; the host refuses a shorter selection rather than hand back a reference that protects nothing.
	SecretValue string `json:"secret_value"`
	OperationID string `json:"operation_id"`
}

// CreateCustomScannerRequest
type CreateCustomScannerRequest struct {
	Source              string             `json:"source"`
	ID                  string             `json:"id"`
	Engine              string             `json:"engine"`
	ScopeKind           string             `json:"scope_kind"`
	Command             []string           `json:"command"`
	OutputParser        string             `json:"output_parser"`
	MapperID            string             `json:"mapper_id,omitempty"`
	Categories          []string           `json:"categories"`
	Label               string             `json:"label,omitempty"`
	Description         string             `json:"description,omitempty"`
	SkipIfBinaryMissing *bool              `json:"skip_if_binary_missing,omitempty"`
	Runtime             *ScanRuntimePolicy `json:"runtime"`
	// Env var names only (never values)
	Env []string `json:"env,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CreateCustomScannerRequest) MarshalJSON() ([]byte, error) {
	type wire CreateCustomScannerRequest
	value := wire(v)
	if value.Command == nil {
		value.Command = []string{}
	}
	if value.Categories == nil {
		value.Categories = []string{}
	}
	return literaljson.Marshal(value)
}

// CreateManagedSecretRequest Stores a value a person entered in project settings. This is the one managed-secret path where a credential travels in a request body: every other path either generates the bytes host-side or slices them from a document the host already holds. The response carries only the capability. Ordinary reads never return the value; authenticated reveal is the sole disclosure path.
type CreateManagedSecretRequest struct {
	Name string `json:"name"`
	// Optional shell variable name. When omitted, derived deterministically from `name`.
	Variable string `json:"variable,omitempty"`
	// Required. A project-scoped capability outlives every chat, so the next chat can only tell what it is by reading this.
	Purpose string `json:"purpose"`
	// The credential. Never echoed back and never returned by an ordinary read. The field is named for what it holds so the host's own request-capture scrubber redacts it by name; renaming it would silently stop that. The floor is the length the screen can tell apart from ordinary text: below it the host refuses rather than mint a reference nothing would ever redact.
	SecretValue string `json:"secret_value"`
	// Optional deadline, at most one year out, after which the agent may no longer substitute this capability. Authenticated human reveal remains available for recovery. Omit for no deadline. This does not alter an external credential.
	AgentUseEndsAt string `json:"agent_use_ends_at,omitempty"`
	// Idempotency key for a retried submission.
	OperationID string `json:"operation_id"`
}

// CreateMcpProviderRequest Create overlay row. Default enabled=false. Provide source=recipe with recipe_id, or source=custom with id and url or command.
type CreateMcpProviderRequest struct {
	Source      string         `json:"source"`
	RecipeID    string         `json:"recipe_id,omitempty"`
	ID          string         `json:"id,omitempty"`
	Enabled     *bool          `json:"enabled,omitempty"`
	ToolLoading McpToolLoading `json:"tool_loading,omitempty"`
	Command     string         `json:"command,omitempty"`
	Args        []string       `json:"args,omitempty"`
	// HTTP MCP URL. A host:port without a scheme is accepted: loopback becomes http://, any other host becomes https://. Remote http:// is refused.
	URL string `json:"url,omitempty"`
	// Stdio env map (write-only; values never returned on GET).
	Env map[string]string `json:"env,omitempty"`
	// Static HTTP headers (write-only).
	Headers map[string]string `json:"headers,omitempty"`
	// Write-only static token. Placement follows credential_wire (default Authorization: Bearer).
	Token          string            `json:"token,omitempty"`
	CredentialWire McpCredentialWire `json:"credential_wire,omitempty"`
	// Header name when credential_wire is header.
	CredentialHeader string `json:"credential_header,omitempty"`
}

// CreateProjectRequest
type CreateProjectRequest struct {
	Name  *string                  `json:"name,omitempty"`
	Roots []CreateProjectRootInput `json:"roots,omitempty"`
	// Materialize as an unsaved draft until the user promotes it.
	Draft bool `json:"draft,omitempty"`
}

// CreateProjectRootInput
type CreateProjectRootInput struct {
	Path string `json:"path"`
	// Display label doubling as the @label addressing token; unique per project (case-insensitive). Blank = derived from the folder basename.
	Label     string `json:"label,omitempty"`
	IsPrimary *bool  `json:"is_primary,omitempty"`
}

// CreateProjectSourceEntryRequest In-app creation of one new project file or folder. Missing parent
// folders are created along the way, so a nested path needs no separate
// call per level. A new file starts empty when content is omitted, or
// carries initial text content and encoding bounded to the 4 MiB encoded
// file limit, matching PUT /source.
type CreateProjectSourceEntryRequest struct {
	// Stable mutation identity; exact retries return the original result and conflicting reuse returns 409 idempotency_conflict.
	OperationID string `json:"operation_id"`
	// Repo-relative path (slash-separated) that must not exist yet;
	// every segment stays inside the selected root.
	Path string `json:"path"`
	// Which kind of entry to create at path
	Kind string `json:"kind"`
	// Attached root the new entry lands on; omitted uses the primary root
	RootID string `json:"root_id,omitempty"`
	// Optional initial text content when creating a file (kind=file); written atomically with absent-only semantics and zero intermediate empty write. Refused for folders.
	Content  string         `json:"content,omitempty"`
	Encoding SourceEncoding `json:"encoding,omitempty"`
	// Worker workspace selector; always refused with 403 source_read_only.
	WorkspaceKey string `json:"workspace_key,omitempty"`
}

// CreateProviderRequest
type CreateProviderRequest struct {
	// Instance id the caller chooses; unique among provider instances.
	ID string `json:"id"`
	// Provider kind for this instance, one of GET /v1/provider-kinds; immutable afterward.
	Kind string `json:"kind"`
	// Omit to take the kind's catalog endpoint; empty for kinds whose endpoint is derived.
	BaseURL string `json:"base_url,omitempty"`
	// Human-facing display name. Empty displays the instance id.
	Label string `json:"label,omitempty"`
	// Optional catalog hint naming a conventional environment variable (docs / UI only). Keys are saved via the credential routes.
	APIKeyEnv string `json:"api_key_env,omitempty"`
	// Whether this AI provider needs an API key. Omit to take the kind's default.
	RequiresAPIKey *bool `json:"requires_api_key,omitempty"`
	// Generation concurrency override. An omitted override uses the provider default.
	MaxConcurrentRequests *int `json:"max_concurrent_requests,omitempty"`
	// True trusts the destination this instance resolves with detected credentials.
	SecretScreenTrusted *bool `json:"secret_screen_trusted,omitempty"`
	// Configured models. Omit so live discovery fills the list.
	Models []ProviderModelConfig `json:"models,omitempty"`
}

// CreateSessionRequest
type CreateSessionRequest struct {
	// Initial session mode. Defaults to Agent.
	Mode      *SessionMode `json:"mode,omitempty"`
	ProjectID string       `json:"project_id"`
	// Active root for this session; defaults to primary when omitted
	WorkspaceRootID string         `json:"workspace_root_id,omitempty"`
	Posture         SessionPosture `json:"posture"`
	// Optional coordinator provider override for this session
	ProviderID string `json:"provider_id,omitempty"`
	// Optional coordinator model override for this session
	Model string `json:"model,omitempty"`
}

// CreateStandingWatchRequest
type CreateStandingWatchRequest struct {
	Name          string               `json:"name"`
	Prompt        string               `json:"prompt"`
	Conditions    []WatchCondition     `json:"conditions"`
	Gate          *WatchGate           `json:"gate,omitempty"`
	MinGapMinutes *int                 `json:"min_gap_minutes,omitempty"`
	Target        *StandingWatchTarget `json:"target,omitempty"`
	// A registered workflow id, optionally pinned as id@version, or the DefaultWorkflowId value for the chat's default workflow.
	WorkflowID           string  `json:"workflow_id,omitempty"`
	ModelID              *string `json:"model_id,omitempty"`
	RunSpendLimitNanoUsd *int64  `json:"run_spend_limit_nano_usd,omitempty"`
	AllowUnpriced        bool    `json:"allow_unpriced,omitempty"`
	DailyRunCap          *int    `json:"daily_run_cap,omitempty"`
	TimeZone             string  `json:"time_zone,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v CreateStandingWatchRequest) MarshalJSON() ([]byte, error) {
	type wire CreateStandingWatchRequest
	value := wire(v)
	if value.Conditions == nil {
		value.Conditions = []WatchCondition{}
	}
	return literaljson.Marshal(value)
}

// CredentialIndexingProgress One attached root's credential-file pass that a session waits on. Counts cover the current pass and are observations, not a completion estimate.
type CredentialIndexingProgress struct {
	RootID              string `json:"root_id"`
	RootLabel           string `json:"root_label"`
	DirectoriesVisited  int    `json:"directories_visited"`
	CredentialFilesRead int    `json:"credential_files_read"`
	// Closed reason why the current credential indexing step is running.
	StepReason CredentialIndexingStepReason `json:"step_reason,omitempty"`
	// Per-root step sequence. The host publishes no progress from a step older than the latest one.
	StepSequence int64 `json:"step_sequence,omitempty"`
	// Monotonic cumulative directories visited across steps for this root lifetime.
	CumulativeDirectoriesVisited int64 `json:"cumulative_directories_visited,omitempty"`
	// Monotonic cumulative credential files read across steps for this root lifetime.
	CumulativeCredentialFilesRead int64 `json:"cumulative_credential_files_read,omitempty"`
}

// CurrentComparisonSource A read-only, immutable snapshot of the current on-disk file. Frames and search remain bounded for files above the editing limit.
type CurrentComparisonSource struct {
	Kind string `json:"kind"`
	// The recorded outside file ID. Use without root_id or path.
	FileID     string `json:"file_id,omitempty"`
	RootID     string `json:"root_id,omitempty"`
	WorktreeID string `json:"worktree_id,omitempty"`
	Path       string `json:"path,omitempty"`
	DecodeAs   string `json:"decode_as,omitempty"`
}

// DenPerfEvent
type DenPerfEvent struct {
	// Den-side observation time (RFC 3339)
	ObservedAt string `json:"observed_at,omitempty"`
	// Debug channel (always "perf" today)
	Channel string `json:"channel,omitempty"`
	// Event name (loop-stall, longtask, …)
	Event string `json:"event"`
	// Optional fields (lag_ms, recent, dur_ms, …)
	Detail map[string]any `json:"detail,omitempty"`
}

// DenPerfEventsRequest
type DenPerfEventsRequest struct {
	Events []DenPerfEvent `json:"events"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v DenPerfEventsRequest) MarshalJSON() ([]byte, error) {
	type wire DenPerfEventsRequest
	value := wire(v)
	if value.Events == nil {
		value.Events = []DenPerfEvent{}
	}
	return literaljson.Marshal(value)
}

// DetectionMatch
type DetectionMatch struct {
	PackID    string `json:"pack_id"`
	RuleID    string `json:"rule_id"`
	RuleTitle string `json:"rule_title"`
	Level     string `json:"level"`
	// Stable task-bounded related-alert grouping id. Informational only; never reusable authority.
	CorrelationID string `json:"correlation_id"`
}

// DetectionPack
type DetectionPack struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
	// Where the pack's bytes came from. bundled and generated ship inside the app, extension arrives with an installed extension pack, and device is a folder imported into the configuration directory.
	Source string `json:"source"`
	// Extension pack carrying this detection pack. Absent only for an imported folder, which belongs to no extension.
	ProviderPackID string `json:"provider_pack_id,omitempty"`
	// Whether this pack can be deleted from the detections catalog. A pack an extension provides is removed by uninstalling that pack.
	Removable bool `json:"removable"`
	Enabled   bool `json:"enabled"`
	// Drop-in alternatives this pack's rules also match, flattened from the pack's equivalents map. Display only.
	EquivalentBinaries []string               `json:"equivalent_binaries,omitempty"`
	Rules              []DetectionRuleSummary `json:"rules"`
	// What this pack could not load — a rule disabled in extension state, refused as a foreign contribution, or that would not parse.
	LoadWarnings []string `json:"load_warnings,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v DetectionPack) MarshalJSON() ([]byte, error) {
	type wire DetectionPack
	value := wire(v)
	if value.Rules == nil {
		value.Rules = []DetectionRuleSummary{}
	}
	return literaljson.Marshal(value)
}

// DetectionPackImportRequest
type DetectionPackImportRequest struct {
	// Absolute path to a folder containing pack.yaml.
	Path    string `json:"path"`
	DryRun  bool   `json:"dry_run,omitempty"`
	Replace bool   `json:"replace,omitempty"`
}

// DetectionPackImportResult
type DetectionPackImportResult struct {
	DryRun        bool                        `json:"dry_run"`
	Pack          DetectionPack               `json:"pack"`
	RejectedRules []DetectionPackRejectedRule `json:"rejected_rules"`
	Ignored       []string                    `json:"ignored"`
	// Cases the folder's own fixtures.yaml declared that did not hold when run through the production adapters. Informational — the pack still imports, because a rule that misses only means silence.
	Rehearsal []string `json:"rehearsal,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v DetectionPackImportResult) MarshalJSON() ([]byte, error) {
	type wire DetectionPackImportResult
	value := wire(v)
	if value.RejectedRules == nil {
		value.RejectedRules = []DetectionPackRejectedRule{}
	}
	if value.Ignored == nil {
		value.Ignored = []string{}
	}
	return literaljson.Marshal(value)
}

// DetectionPackList
type DetectionPackList struct {
	Packs []DetectionPack `json:"packs"`
	// Rows in this project's detection-packs.yaml overlay the merge refused, keyed by pack id. Present only when the request named a project whose overlay applies; a refused row changed nothing, so without this a pack the person believes they turned off is still running.
	Rejected map[string]DetectionPackRejectedRow `json:"rejected"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v DetectionPackList) MarshalJSON() ([]byte, error) {
	type wire DetectionPackList
	value := wire(v)
	if value.Packs == nil {
		value.Packs = []DetectionPack{}
	}
	if value.Rejected == nil {
		value.Rejected = map[string]DetectionPackRejectedRow{}
	}
	return literaljson.Marshal(value)
}

// DetectionPackRejectedRow
type DetectionPackRejectedRow struct {
	// The pack id the row named. Absent when the row omitted one.
	ID   string                  `json:"id,omitempty"`
	Code DetectionPackRejectCode `json:"code"`
	// What was wrong, for display beside the row.
	Detail string `json:"detail,omitempty"`
}

// DetectionRuleSummary
type DetectionRuleSummary struct {
	ID                string   `json:"id"`
	Title             string   `json:"title"`
	Description       string   `json:"description,omitempty"`
	Level             string   `json:"level"`
	Supported         bool     `json:"supported"`
	UnsupportedReason string   `json:"unsupported_reason,omitempty"`
	References        []string `json:"references,omitempty"`
	// Approval asks for this rule since the app started. Process-lifetime only; not persisted across restarts.
	RecentAsks int `json:"recent_asks,omitempty"`
}

// DismissVerifySettingsRequest
type DismissVerifySettingsRequest struct {
	Dismissed bool `json:"dismissed"`
}

// DraftVersion
type DraftVersion struct {
	VersionIndex int    `json:"version_index"`
	Body         string `json:"body"`
	// Structured reject Code for superseded attempts; empty for committed/final snapshots
	OutcomeCode string `json:"outcome_code"`
	// Host-resolved short UI label for outcome_code (hint catalog); empty when code is empty — Den may fall back to Superseded
	OutcomeLabel string    `json:"outcome_label,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// DraftVersionsResponse
type DraftVersionsResponse struct {
	Versions []DraftVersion `json:"versions"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v DraftVersionsResponse) MarshalJSON() ([]byte, error) {
	type wire DraftVersionsResponse
	value := wire(v)
	if value.Versions == nil {
		value.Versions = []DraftVersion{}
	}
	return literaljson.Marshal(value)
}

// EditorCommandHistory Exact text transition of an explicit editor command, replayable independently of later shared edits.
type EditorCommandHistory struct {
	OperationID  string `json:"operation_id"`
	Epoch        int64  `json:"epoch"`
	BeforeUpdate []byte `json:"before_update"`
	Update       []byte `json:"update"`
}

// EditorDocument Accepted collaborative document for a stable logical file in the project branch.
type EditorDocument struct {
	// Original revision reserved for this save operation when its publication already has a durable journal. The document itself is the current accepted state.
	SaveRevision int64 `json:"save_revision,omitempty"`
	// Path to the earlier version left aside on disk when the save landed without atomic exchange and the final unlink failed.
	SaveRemainder       string                `json:"save_remainder,omitempty"`
	CommandHistory      *EditorCommandHistory `json:"command_history,omitempty"`
	Epoch               int64                 `json:"epoch"`
	StateVector         []byte                `json:"state_vector"`
	CRDTUpdate          []byte                `json:"crdt_update"`
	ReplicaID           uint32                `json:"replica_id,omitempty"`
	PublishedRevision   int64                 `json:"published_revision"`
	AcceptedRevision    int64                 `json:"accepted_revision,omitempty"`
	AcceptedOperationID string                `json:"accepted_operation_id,omitempty"`
	Participants        []EditorParticipant   `json:"participants"`
	ID                  string                `json:"id"`
	ProjectID           string                `json:"project_id"`
	WorkspaceID         string                `json:"workspace_id"`
	BranchID            string                `json:"branch_id,omitempty"`
	CheckoutUnavailable bool                  `json:"checkout_unavailable,omitempty"`
	FileID              string                `json:"file_id"`
	RootID              string                `json:"root_id"`
	Path                string                `json:"path"`
	// Normalized saved base; omitted when byte-identical to the accepted text, which crdt_update carries with line endings normalized to LF.
	BaseContent  *string        `json:"base_content,omitempty"`
	BaseSHA256   string         `json:"base_sha256"`
	Encoding     SourceEncoding `json:"encoding"`
	SizeBytes    int64          `json:"size_bytes"`
	EOL          string         `json:"eol"`
	BaseEOL      string         `json:"base_eol"`
	MixedEOL     bool           `json:"mixed_eol"`
	BaseMixedEOL bool           `json:"base_mixed_eol"`
	Revision     int64          `json:"revision"`
	Dirty        bool           `json:"dirty"`
	Diverged     bool           `json:"diverged"`
	// The path has no file on disk. The document keeps its draft and saved base; a save recreates the file, and a file that reappears merges in as an outside change.
	Absent bool `json:"absent"`
	// The retained state holding an agent edit this draft carries and disk does not, so reload and discard can say it is recoverable. Omitted once a save settles the hold.
	HeldAgentVersionID *string            `json:"held_agent_version_id,omitempty"`
	SecretScreenStatus SecretScreenStatus `json:"secret_screen_status"`
	SecretScreen       *SecretScreen      `json:"secret_screen,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v EditorDocument) MarshalJSON() ([]byte, error) {
	type wire EditorDocument
	value := wire(v)
	if value.Participants == nil {
		value.Participants = []EditorParticipant{}
	}
	return literaljson.Marshal(value)
}

// EditorDocumentChange
type EditorDocumentChange struct {
	SessionID    string `json:"session_id"`
	SessionTitle string `json:"session_title"`
	Turn         int    `json:"turn"`
	Revision     int64  `json:"revision"`
	Epoch        int64  `json:"epoch"`
	OperationID  string `json:"operation_id"`
	ActorKind    string `json:"actor_kind"`
	// Person who made a user or restore change; empty for agent changes.
	PersonID string `json:"person_id"`
	// Client the person used; empty for agent changes.
	ClientID   string    `json:"client_id"`
	RevertedBy string    `json:"reverted_by"`
	CreatedAt  time.Time `json:"created_at"`
}

// EditorDocumentChanges
type EditorDocumentChanges struct {
	Changes    []EditorDocumentChange `json:"changes"`
	NextCursor string                 `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v EditorDocumentChanges) MarshalJSON() ([]byte, error) {
	type wire EditorDocumentChanges
	value := wire(v)
	if value.Changes == nil {
		value.Changes = []EditorDocumentChange{}
	}
	return literaljson.Marshal(value)
}

// EditorDocumentCommandRequest
type EditorDocumentCommandRequest struct {
	// Invoking replica's state vector. Requests an exact command transition for its document undo history.
	HistoryVector []byte `json:"history_vector,omitempty"`
	// Focused chat when this change was authored; omitted when unaffiliated. The host records the chat's turn at acceptance and drops a chat it cannot place instead of refusing the change.
	SessionID   string `json:"session_id,omitempty"`
	OperationID string `json:"operation_id"`
	// Invoking editor client.
	ClientID string `json:"client_id"`
	// Document revision the command was authored against.
	ExpectedRevision int64 `json:"expected_revision"`
}

// EditorDocumentEvent Document invalidation and presentation metadata. Reconcile through state-vector synchronization; events never transport document text.
type EditorDocumentEvent struct {
	Epoch               int64               `json:"epoch,omitempty"`
	PublishedRevision   int64               `json:"published_revision,omitempty"`
	Participants        []EditorParticipant `json:"participants,omitempty"`
	ID                  string              `json:"id"`
	ProjectID           string              `json:"project_id"`
	WorkspaceID         string              `json:"workspace_id"`
	BranchID            string              `json:"branch_id,omitempty"`
	CheckoutUnavailable bool                `json:"checkout_unavailable,omitempty"`
	FileID              string              `json:"file_id"`
	RootID              string              `json:"root_id"`
	Path                string              `json:"path"`
	BaseSHA256          string              `json:"base_sha256"`
	Encoding            SourceEncoding      `json:"encoding"`
	SizeBytes           int64               `json:"size_bytes"`
	EOL                 string              `json:"eol"`
	BaseEOL             string              `json:"base_eol"`
	MixedEOL            bool                `json:"mixed_eol"`
	BaseMixedEOL        bool                `json:"base_mixed_eol"`
	Revision            int64               `json:"revision"`
	Dirty               bool                `json:"dirty"`
	Diverged            bool                `json:"diverged"`
	// The path has no file on disk. The document keeps its draft and saved base; a save recreates the file, and a file that reappears merges in as an outside change.
	Absent bool `json:"absent"`
	// The retained state holding an agent edit this draft carries and disk does not. Omitted once a save settles the hold.
	HeldAgentVersionID *string            `json:"held_agent_version_id,omitempty"`
	SecretScreenStatus SecretScreenStatus `json:"secret_screen_status"`
	// Whether the accepted text changed during this transition.
	ContentChanged bool          `json:"content_changed"`
	SecretScreen   *SecretScreen `json:"secret_screen,omitempty"`
}

// EditorDocumentStatus Accepted document metadata without text, replica admission, or filesystem reconciliation.
type EditorDocumentStatus struct {
	ID                  string `json:"id"`
	FileID              string `json:"file_id"`
	RootID              string `json:"root_id"`
	Path                string `json:"path"`
	BranchID            string `json:"branch_id"`
	CheckoutUnavailable bool   `json:"checkout_unavailable,omitempty"`
	Revision            int64  `json:"revision"`
	Epoch               int64  `json:"epoch"`
	PublishedRevision   int64  `json:"published_revision"`
	Dirty               bool   `json:"dirty"`
	Diverged            bool   `json:"diverged"`
	// The path has no file on disk. The document keeps its draft and saved base; a save recreates the file, and a file that reappears merges in as an outside change.
	Absent             bool           `json:"absent"`
	BaseSHA256         string         `json:"base_sha256"`
	SizeBytes          int64          `json:"size_bytes"`
	Encoding           SourceEncoding `json:"encoding"`
	EOL                string         `json:"eol"`
	BaseEOL            string         `json:"base_eol"`
	MixedEOL           bool           `json:"mixed_eol"`
	BaseMixedEOL       bool           `json:"base_mixed_eol"`
	HeldAgentVersionID string         `json:"held_agent_version_id,omitempty"`
}

// EditorDocumentStatuses
type EditorDocumentStatuses struct {
	Documents []EditorDocumentStatus `json:"documents"`
	Missing   []string               `json:"missing"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v EditorDocumentStatuses) MarshalJSON() ([]byte, error) {
	type wire EditorDocumentStatuses
	value := wire(v)
	if value.Documents == nil {
		value.Documents = []EditorDocumentStatus{}
	}
	if value.Missing == nil {
		value.Missing = []string{}
	}
	return literaljson.Marshal(value)
}

// EditorDocumentStatusesRequest
type EditorDocumentStatusesRequest struct {
	DocumentIds []string `json:"document_ids"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v EditorDocumentStatusesRequest) MarshalJSON() ([]byte, error) {
	type wire EditorDocumentStatusesRequest
	value := wire(v)
	if value.DocumentIds == nil {
		value.DocumentIds = []string{}
	}
	return literaljson.Marshal(value)
}

// EditorParticipant
type EditorParticipant struct {
	ClientID string `json:"client_id"`
	// Person working in this client. A client belongs to one person.
	PersonID string `json:"person_id"`
	// Host-assigned fallback window number, stable across documents and reconnects for this host lifetime. Desktop presentation uses its native window registry.
	WindowNumber int                   `json:"window_number,omitempty"`
	Ranges       []EditorPresenceRange `json:"ranges"`
	Main         int                   `json:"main"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v EditorParticipant) MarshalJSON() ([]byte, error) {
	type wire EditorParticipant
	value := wire(v)
	if value.Ranges == nil {
		value.Ranges = []EditorPresenceRange{}
	}
	return literaljson.Marshal(value)
}

// EditorPresenceRange
type EditorPresenceRange struct {
	Anchor []byte `json:"anchor"`
	Head   []byte `json:"head"`
}

// EditorReplicaFrame Differential accepted replica state. Text is carried by crdt_update; base_content is included only when the requested base_sha256 differs.
type EditorReplicaFrame struct {
	Epoch               int64               `json:"epoch"`
	StateVector         []byte              `json:"state_vector"`
	CRDTUpdate          []byte              `json:"crdt_update"`
	ReplicaID           uint32              `json:"replica_id,omitempty"`
	PublishedRevision   int64               `json:"published_revision"`
	AcceptedRevision    int64               `json:"accepted_revision,omitempty"`
	AcceptedOperationID string              `json:"accepted_operation_id,omitempty"`
	Participants        []EditorParticipant `json:"participants"`
	ID                  string              `json:"id"`
	ProjectID           string              `json:"project_id"`
	WorkspaceID         string              `json:"workspace_id"`
	BranchID            string              `json:"branch_id,omitempty"`
	CheckoutUnavailable bool                `json:"checkout_unavailable,omitempty"`
	FileID              string              `json:"file_id"`
	RootID              string              `json:"root_id"`
	Path                string              `json:"path"`
	// Normalized saved base; omitted when the request already has this base_sha256.
	BaseContent  *string        `json:"base_content,omitempty"`
	BaseSHA256   string         `json:"base_sha256"`
	Encoding     SourceEncoding `json:"encoding"`
	SizeBytes    int64          `json:"size_bytes"`
	EOL          string         `json:"eol"`
	BaseEOL      string         `json:"base_eol"`
	MixedEOL     bool           `json:"mixed_eol"`
	BaseMixedEOL bool           `json:"base_mixed_eol"`
	Revision     int64          `json:"revision"`
	Dirty        bool           `json:"dirty"`
	Diverged     bool           `json:"diverged"`
	// The path has no file on disk. The document keeps its draft and saved base; a save recreates the file, and a file that reappears merges in as an outside change.
	Absent bool `json:"absent"`
	// The retained state holding an agent edit this draft carries and disk does not, so reload and discard can say it is recoverable. Omitted once a save settles the hold.
	HeldAgentVersionID *string            `json:"held_agent_version_id,omitempty"`
	SecretScreenStatus SecretScreenStatus `json:"secret_screen_status"`
	SecretScreen       *SecretScreen      `json:"secret_screen,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v EditorReplicaFrame) MarshalJSON() ([]byte, error) {
	type wire EditorReplicaFrame
	value := wire(v)
	if value.Participants == nil {
		value.Participants = []EditorParticipant{}
	}
	return literaljson.Marshal(value)
}

// EffectComparisonSource
type EffectComparisonSource struct {
	Kind     string `json:"kind"`
	EffectID string `json:"effect_id"`
}

// ElevatedAccessRecord
type ElevatedAccessRecord struct {
	ID        string                 `json:"id"`
	Kind      string                 `json:"kind"`
	Title     string                 `json:"title"`
	Scope     ApprovalGrantScope     `json:"scope"`
	Effects   []ElevatedAccessEffect `json:"effects"`
	ExpiresAt *time.Time             `json:"expires_at,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ElevatedAccessRecord) MarshalJSON() ([]byte, error) {
	type wire ElevatedAccessRecord
	value := wire(v)
	if value.Effects == nil {
		value.Effects = []ElevatedAccessEffect{}
	}
	return literaljson.Marshal(value)
}

// ElevatedAccessRevokeResult
type ElevatedAccessRevokeResult struct {
	ID          string       `json:"id"`
	Disposition string       `json:"disposition"`
	Code        ApiErrorCode `json:"code,omitempty"`
	Message     string       `json:"message,omitempty"`
}

// ElevatedAccessSummary
type ElevatedAccessSummary struct {
	// False when Advanced turns approvals off.
	ApprovalsEnabled bool                   `json:"approvals_enabled"`
	RootSessionID    string                 `json:"root_session_id"`
	Total            int                    `json:"total"`
	Records          []ElevatedAccessRecord `json:"records"`
	SharedScopes     []ApprovalGrantScope   `json:"shared_scopes"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ElevatedAccessSummary) MarshalJSON() ([]byte, error) {
	type wire ElevatedAccessSummary
	value := wire(v)
	if value.Records == nil {
		value.Records = []ElevatedAccessRecord{}
	}
	if value.SharedScopes == nil {
		value.SharedScopes = []ApprovalGrantScope{}
	}
	return literaljson.Marshal(value)
}

// EngineWork Named counts of work the engine started since it began, grouped by family. The engine serves it over the API and, when the profile's `settings.yaml` sets `diagnostics.work_snapshot: true`, keeps the same document in the owner-only runtime file `engine-work.json` in the profile directory, rewritten once per batch of counted changes. A caller compares two reads to count the work between them; the counts do not depend on how long that took. New names may appear in any subsystem without a format change; `format` advances only when an existing name changes meaning or a name is removed.
type EngineWork struct {
	// Meaning version of the counter and gauge names.
	Format int64 `json:"format"`
	// Increments counted since the engine started: one per count added to a family other than `periodic_wakes` and `store_statements_by_loop`, and one per store statement and committed store transaction. A document with a higher sequence reflects more counted work; periodic loop wakes and runtime values are read with the document and do not advance it.
	Sequence int64 `json:"sequence"`
	// Monotonic counts by family, then by counter name or label value. A counter never falls while the engine runs, and a family appears once it has counted something. Families keyed by counter name: `runtime` (goroutines_created, gc_cycles), `store` (statements, transactions, rows and pages), `process` (launches), `source_feed` (change_flushes, changes_flushed), `scan` (root_dispatches, claims_deferred), `search` (queries, pages) and `catalog_write_admissions` (acquired, waited). Families keyed by label value: `periodic_wakes` by loop name, counting each wake of a loop that runs on a fixed period; `search_queries_by_budget` by budget (interactive, complete), counting fresh queries; `search_answer_issues` by `<budget>.<reason>`, counting each issue reason a fresh query's answer reports, once per query; `scheduled_wakes` by loop name, counting wakes such a loop armed sooner for due work; `process_launches_by_program` by the executable base name a launch runs; `process_launches_by_kind` by the launch kind of a prepared launch; `api_requests` and `api_requests_completed` by operation ID, counting requests to non-streaming operations as their route matches and as their handler returns; `api_streams_opened` and `api_streams_closed` by operation ID for event streams, which stay open until the client leaves; `catalog_walks_started`, `catalog_walks_full` and `catalog_walks_completed` by source root ID; `broker_acquired`, `broker_waited` and `broker_delayed_with_free_slot` (a grant that waited although its request fit when made) by background resource; `broker_released` by background resource, counting each granted request's release once; `broker_peak_requesters` by background resource, the most requests ever holding or awaiting it at once, which never falls; `startup_tasks`, `background_runner_starts` and `background_runner_attempts` by task name; and `model_discovery_fetches`, `model_discovery_cache_hits`, `model_discovery_joins` and `model_discovery_errors` by provider ID; `store_statements_by_loop` by periodic loop name, counting store statements run under that loop; `blocking_waits` by `<operation>.<kind>`, counting each time a caller found a resource or condition unavailable and blocked, with kinds `lease`, `lock`, `catalog_readiness`, `watcher_settle` and `discovery_fetch`; and `poll_iterations` by `<operation>.<loop>`, counting each recheck after a sleep in a loop waiting on a condition. The operation is the API operation ID of the request that waited, `startup` for recovery work while the engine starts, `prompt_run` for a session turn, or `background` for work outside any operation.
	Counters map[string]map[string]int64 `json:"counters"`
	// Current amounts by family, then by name: `runtime` (goroutines), `periodic_period_ms` (each periodic loop's shortest declared period), `periodic_peak_instances` (each periodic loop's peak number of concurrent instances), `periodic_statements_per_wake` (the fixed store statements each periodic loop declares one wake runs when it finds no work, zero when it declares none), `broker_capacity` (the host admission broker's configured capacity: each resource's total under its name, the share background requests compete for under `<resource>.background` where an interactive reserve holds some back, and each lane's bound under `<resource>.per_lane` where lanes are bounded) and `declared_waits` (by `<operation>.<kind>`, the most blocking waits of that kind one run of the operation makes by design).
	Gauges map[string]map[string]int64 `json:"gauges"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v EngineWork) MarshalJSON() ([]byte, error) {
	type wire EngineWork
	value := wire(v)
	if value.Counters == nil {
		value.Counters = map[string]map[string]int64{}
	}
	if value.Gauges == nil {
		value.Gauges = map[string]map[string]int64{}
	}
	return literaljson.Marshal(value)
}

// ErrorResponse Every API error body. `code` identifies the condition and maps to exactly one HTTP status; clients branch on it, never on `message` or the status alone. The presentation fields are rendered from the host notice catalog.
type ErrorResponse struct {
	// Machine-readable error code
	Code ApiErrorCode `json:"code"`
	// User-facing message for this occurrence (rendered server-side)
	Message string `json:"message"`
	// Structured context for the code, such as `field` for `invalid_request`, `param` for `invalid_query`, or `errors` for `workflow_validation_failed`.
	Details map[string]any `json:"details,omitempty"`
	// User-facing notice title (rendered server-side)
	Title string `json:"title,omitempty"`
	// Catalog signal that the same operation may succeed when retried.
	Retryable bool `json:"retryable,omitempty"`
	// Hint for agent or user recovery
	SuggestedAction string `json:"suggested_action,omitempty"`
	// Structured in-app destinations for the remedy; clients never infer them from copy.
	Actions []NoticeAction `json:"actions,omitempty"`
	// Host-declared tier for the underlying notice; always `non_catastrophic` on an HTTP error body, which requires a request the user was able to make.
	Tier NoticeTier `json:"tier,omitempty"`
	// Host-declared scope for the underlying notice, so a failed request surfaces where it belongs rather than wherever the user happens to be.
	Scope NoticeScope `json:"scope,omitempty"`
	// Which declared resolution produced `tier`/`scope`.
	Resolution string `json:"resolution,omitempty"`
}

// ExcludedWorkflow
type ExcludedWorkflow struct {
	ID      string                   `json:"id,omitempty"`
	Version string                   `json:"version,omitempty"`
	Path    string                   `json:"path"`
	Errors  []ComposeValidationError `json:"errors"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ExcludedWorkflow) MarshalJSON() ([]byte, error) {
	type wire ExcludedWorkflow
	value := wire(v)
	if value.Errors == nil {
		value.Errors = []ComposeValidationError{}
	}
	return literaljson.Marshal(value)
}

// ExtensionConfigurationRequest
type ExtensionConfigurationRequest struct {
	// Pack id to complete replacement block; an empty block removes that pack configuration
	Packs            map[string]map[string]any `json:"packs,omitempty"`
	ExpectedRevision string                    `json:"expected_revision"`
}

// ExtensionDesiredPack
type ExtensionDesiredPack struct {
	ID     string `json:"id"`
	Source string `json:"source,omitempty"`
	// SemVer constraint for release selection
	Version string `json:"version,omitempty"`
	// Exact Git ref pin; mutually exclusive with version
	Ref string `json:"ref,omitempty"`
	// Link an author directory; disk changes contribute immediately and mark the pack for Reload from disk
	Development bool  `json:"development,omitempty"`
	Enabled     *bool `json:"enabled,omitempty"`
	// Project id that accepted this pack as a suggestion.
	InstalledFrom string `json:"installed_from,omitempty"`
}

// ExtensionDesiredState
type ExtensionDesiredState struct {
	Format   int                    `json:"format"`
	Packs    []ExtensionDesiredPack `json:"packs"`
	Disabled []string               `json:"disabled"`
	Own      map[string]string      `json:"own"`
	// Per-pack behavior values (pack id → property → value)
	Configuration map[string]map[string]any `json:"configuration,omitempty"`
	// Device-wide pack ids declined from project suggestions.
	Declined []string `json:"declined,omitempty"`
	// Merged desired state as YAML for Desired state tab
	YAML string `json:"yaml,omitempty"`
	// e.g. device vs project merge note
	ScopeNote string `json:"scope_note,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ExtensionDesiredState) MarshalJSON() ([]byte, error) {
	type wire ExtensionDesiredState
	value := wire(v)
	if value.Packs == nil {
		value.Packs = []ExtensionDesiredPack{}
	}
	if value.Disabled == nil {
		value.Disabled = []string{}
	}
	if value.Own == nil {
		value.Own = map[string]string{}
	}
	return literaljson.Marshal(value)
}

// ExtensionDiagnostic
type ExtensionDiagnostic struct {
	Code          string                      `json:"code"`
	Message       string                      `json:"message"`
	Severity      ExtensionDiagnosticSeverity `json:"severity"`
	UnitID        string                      `json:"unit_id,omitempty"`
	PackID        string                      `json:"pack_id,omitempty"`
	MCPProviderID string                      `json:"mcp_provider_id,omitempty"`
	ScannerID     string                      `json:"scanner_id,omitempty"`
}

// ExtensionInstallRequest
type ExtensionInstallRequest struct {
	// Git URL, file://, or path:…
	Source string `json:"source"`
	// SemVer constraint; defaults to * and is mutually exclusive with ref
	Version string `json:"version,omitempty"`
	// Exact Git ref pin; mutually exclusive with version
	Ref              string `json:"ref,omitempty"`
	ExpectedRevision string `json:"expected_revision"`
}

// ExtensionInstallResponse An install reports the generation it committed like every other write, plus the package identity only an install resolves.
type ExtensionInstallResponse struct {
	View             ExtensionsCatalogView `json:"view"`
	PackID           string                `json:"pack_id"`
	PackageRoot      string                `json:"package_root"`
	ResolvedRevision string                `json:"resolved_revision,omitempty"`
	Version          string                `json:"version,omitempty"`
	Warnings         []string              `json:"warnings,omitempty"`
}

// ExtensionMetaPackInstallRequest
type ExtensionMetaPackInstallRequest struct {
	Source string `json:"source"`
	// SemVer constraint; defaults to * and is mutually exclusive with ref
	Version string `json:"version,omitempty"`
	// Exact Git ref; mutually exclusive with version
	Ref              string `json:"ref,omitempty"`
	ExpectedRevision string `json:"expected_revision"`
}

// ExtensionMetaPackSummary
type ExtensionMetaPackSummary struct {
	ID            string                  `json:"id"`
	Name          string                  `json:"name"`
	Version       string                  `json:"version"`
	Kind          ExtensionPackKind       `json:"kind"`
	Status        ExtensionMetaPackStatus `json:"status"`
	Members       []string                `json:"members"`
	ConflictsWith []string                `json:"conflicts_with"`
	Extends       []string                `json:"extends"`
	Diagnostics   []ExtensionDiagnostic   `json:"diagnostics"`
	Removable     bool                    `json:"removable"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ExtensionMetaPackSummary) MarshalJSON() ([]byte, error) {
	type wire ExtensionMetaPackSummary
	value := wire(v)
	if value.Members == nil {
		value.Members = []string{}
	}
	if value.ConflictsWith == nil {
		value.ConflictsWith = []string{}
	}
	if value.Extends == nil {
		value.Extends = []string{}
	}
	if value.Diagnostics == nil {
		value.Diagnostics = []ExtensionDiagnostic{}
	}
	return literaljson.Marshal(value)
}

// ExtensionMutationResponse The catalog generation this mutation committed, plus what only a write can report. A caller applies this and is current; it never has to read back the state it just wrote.
type ExtensionMutationResponse struct {
	View     ExtensionsCatalogView `json:"view"`
	Warnings []string              `json:"warnings,omitempty"`
}

// ExtensionPackActionResponse Update and Reload report the generation they committed, plus the package identity the re-resolve settled on.
type ExtensionPackActionResponse struct {
	View             ExtensionsCatalogView `json:"view"`
	PackID           string                `json:"pack_id"`
	ResolvedRevision string                `json:"resolved_revision,omitempty"`
	Version          string                `json:"version,omitempty"`
	Message          string                `json:"message,omitempty"`
	Warnings         []string              `json:"warnings,omitempty"`
}

// ExtensionPackSummary
type ExtensionPackSummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Installed canonical SemVer from extension.yaml
	Version string `json:"version"`
	// Root constraint from extensions.yaml; absent for transitive and stock packages
	VersionConstraint string `json:"version_constraint,omitempty"`
	// Exact immutable Git revision from the scope lock
	ResolvedRevision string `json:"resolved_revision,omitempty"`
	// SHA-256 package tree integrity from the scope lock
	Integrity string `json:"integrity,omitempty"`
	// Host API constraint declared by the package
	ExtensionAPI      string                     `json:"extension_api"`
	InstallationState string                     `json:"installation_state"`
	InstallationScope ExtensionInstallationScope `json:"installation_scope"`
	// Direct dependency package ids mapped to requested SemVer constraints
	Dependencies  map[string]string      `json:"dependencies"`
	DependencyOf  []string               `json:"dependency_of,omitempty"`
	Source        string                 `json:"source,omitempty"`
	Ref           string                 `json:"ref,omitempty"`
	Kind          ExtensionPackKind      `json:"kind"`
	Enabled       bool                   `json:"enabled"`
	Removable     bool                   `json:"removable"`
	UnitCount     int                    `json:"unit_count"`
	HasProfile    bool                   `json:"has_profile"`
	BlockedReason ExtensionBlockedReason `json:"blocked_reason,omitempty"`
	// Scanner ids that must be enabled and runnable in Scanners Settings; never auto-enabled here
	UnmetRequiresScanners []string `json:"unmet_requires_scanners,omitempty"`
	Contributing          bool     `json:"contributing"`
	// Linked folder changed on disk; the pack still contributes current bytes until Reload from disk
	NeedsReload bool `json:"needs_reload,omitempty"`
	// Optional feature/capability label from extension.yaml
	Feature string `json:"feature,omitempty"`
	// Discovered meta-pack ids that list this pack as a member
	MetaPackIDs []string `json:"meta_pack_ids"`
	// Project id that accepted this pack as a suggestion.
	InstalledFrom string `json:"installed_from,omitempty"`
	// How many projects currently suggest this pack.
	ReferencedBy int `json:"referenced_by,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ExtensionPackSummary) MarshalJSON() ([]byte, error) {
	type wire ExtensionPackSummary
	value := wire(v)
	if value.Dependencies == nil {
		value.Dependencies = map[string]string{}
	}
	if value.MetaPackIDs == nil {
		value.MetaPackIDs = []string{}
	}
	return literaljson.Marshal(value)
}

// ExtensionPackUpdateStatus
type ExtensionPackUpdateStatus struct {
	PackID            string                   `json:"pack_id"`
	Available         bool                     `json:"available"`
	CurrentVersion    string                   `json:"current_version,omitempty"`
	CandidateVersion  string                   `json:"candidate_version,omitempty"`
	CurrentRevision   string                   `json:"current_revision,omitempty"`
	CandidateRevision string                   `json:"candidate_revision,omitempty"`
	Changes           []ExtensionPackageChange `json:"changes"`
	Message           string                   `json:"message,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ExtensionPackUpdateStatus) MarshalJSON() ([]byte, error) {
	type wire ExtensionPackUpdateStatus
	value := wire(v)
	if value.Changes == nil {
		value.Changes = []ExtensionPackageChange{}
	}
	return literaljson.Marshal(value)
}

// ExtensionPackageChange
type ExtensionPackageChange struct {
	PackID            string                     `json:"pack_id"`
	CurrentVersion    string                     `json:"current_version,omitempty"`
	CandidateVersion  string                     `json:"candidate_version,omitempty"`
	CurrentRevision   string                     `json:"current_revision,omitempty"`
	CandidateRevision string                     `json:"candidate_revision,omitempty"`
	Kind              ExtensionPackageChangeKind `json:"kind"`
}

// ExtensionRevisionRequest
type ExtensionRevisionRequest struct {
	// Extension-state revision the caller last observed
	ExpectedRevision string `json:"expected_revision"`
}

// ExtensionSuggestion
type ExtensionSuggestion struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	// Version constraint from the project suggestion.
	Version string `json:"version,omitempty"`
	Ref     string `json:"ref,omitempty"`
	// Untrusted display summary of what the pack would add.
	Contributes      string                    `json:"contributes,omitempty"`
	InstalledVersion string                    `json:"installed_version,omitempty"`
	Status           ExtensionSuggestionStatus `json:"status"`
	// Suggested configuration values. Display only; never applied from the repo.
	Configuration map[string]any `json:"configuration,omitempty"`
}

// ExtensionSuggestionsAcceptRequest
type ExtensionSuggestionsAcceptRequest struct {
	PackIDs          []string `json:"pack_ids"`
	ExpectedRevision string   `json:"expected_revision"`
	// Must match the proposal returned by GET; changes are rejected before install.
	ExpectedSuggestionRevision string `json:"expected_suggestion_revision"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ExtensionSuggestionsAcceptRequest) MarshalJSON() ([]byte, error) {
	type wire ExtensionSuggestionsAcceptRequest
	value := wire(v)
	if value.PackIDs == nil {
		value.PackIDs = []string{}
	}
	return literaljson.Marshal(value)
}

// ExtensionSuggestionsResponse
type ExtensionSuggestionsResponse struct {
	ProjectID string `json:"project_id"`
	// Digest of the exact parsed project proposal returned in this response.
	SuggestionRevision string                `json:"suggestion_revision"`
	Suggestions        []ExtensionSuggestion `json:"suggestions"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ExtensionSuggestionsResponse) MarshalJSON() ([]byte, error) {
	type wire ExtensionSuggestionsResponse
	value := wire(v)
	if value.Suggestions == nil {
		value.Suggestions = []ExtensionSuggestion{}
	}
	return literaljson.Marshal(value)
}

// ExtensionUnitContribution
type ExtensionUnitContribution struct {
	PackID string `json:"pack_id"`
	Path   string `json:"path"`
	// Contribution body (UTF-8 YAML/md) for inspect panes
	Content string `json:"content,omitempty"`
}

// ExtensionUnitDetail
type ExtensionUnitDetail struct {
	// Whether project scope may disable this unit under the host catalog floor.
	ProjectDisableAllowed bool                        `json:"project_disable_allowed"`
	ID                    string                      `json:"id"`
	Kind                  string                      `json:"kind"`
	Title                 string                      `json:"title,omitempty"`
	Status                ExtensionUnitStatus         `json:"status"`
	WinnerPackID          string                      `json:"winner_pack_id,omitempty"`
	Contributions         []ExtensionUnitContribution `json:"contributions"`
	// Winner body when status is loaded or owned
	Content string `json:"content,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ExtensionUnitDetail) MarshalJSON() ([]byte, error) {
	type wire ExtensionUnitDetail
	value := wire(v)
	if value.Contributions == nil {
		value.Contributions = []ExtensionUnitContribution{}
	}
	return literaljson.Marshal(value)
}

// ExtensionUnitSummary
type ExtensionUnitSummary struct {
	// Whether project scope may disable this unit under the host catalog floor.
	ProjectDisableAllowed bool                        `json:"project_disable_allowed"`
	ID                    string                      `json:"id"`
	Kind                  string                      `json:"kind"`
	Title                 string                      `json:"title,omitempty"`
	Status                ExtensionUnitStatus         `json:"status"`
	WinnerPackID          string                      `json:"winner_pack_id,omitempty"`
	Contributions         []ExtensionUnitContribution `json:"contributions"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ExtensionUnitSummary) MarshalJSON() ([]byte, error) {
	type wire ExtensionUnitSummary
	value := wire(v)
	if value.Contributions == nil {
		value.Contributions = []ExtensionUnitContribution{}
	}
	return literaljson.Marshal(value)
}

// ExtensionsCatalogView One catalog generation, whole. Packs, the units they resolve to, the diagnostics against them, and the desired state that selected them come from one resolve, so no two fields can disagree about the same pack. Every mutation returns this too — a write reports the catalog in force exactly as a read does, which is what lets a client apply the result instead of asking again.
type ExtensionsCatalogView struct {
	// Extension-state revision. Identifies this generation, carries into the next mutation as expected_revision, and is the ETag on reads.
	Revision    string                     `json:"revision"`
	Packs       []ExtensionPackSummary     `json:"packs"`
	MetaPacks   []ExtensionMetaPackSummary `json:"meta_packs"`
	Diagnostics []ExtensionDiagnostic      `json:"diagnostics"`
	// Effective units this generation resolved
	Units   []ExtensionUnitSummary `json:"units"`
	Desired ExtensionDesiredState  `json:"desired"`
	// The intent file this generation was resolved from
	DesiredPath string `json:"desired_path"`
	Conflicts   int    `json:"conflicts,omitempty"`
	// False when any unit is in conflict
	OK bool `json:"ok"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ExtensionsCatalogView) MarshalJSON() ([]byte, error) {
	type wire ExtensionsCatalogView
	value := wire(v)
	if value.Packs == nil {
		value.Packs = []ExtensionPackSummary{}
	}
	if value.MetaPacks == nil {
		value.MetaPacks = []ExtensionMetaPackSummary{}
	}
	if value.Diagnostics == nil {
		value.Diagnostics = []ExtensionDiagnostic{}
	}
	if value.Units == nil {
		value.Units = []ExtensionUnitSummary{}
	}
	return literaljson.Marshal(value)
}

// ExternalAccess
type ExternalAccess struct {
	Modes             []ExternalAccessMode            `json:"modes"`
	VisibilitySummary ExternalAccessVisibilitySummary `json:"visibility_summary"`
	// Deduped observed mediated endpoints (host+port+transport+decision) with attempt counts. Declarations never appear here.
	Endpoints []ExternalAccessEndpoint `json:"endpoints,omitempty"`
	// Applied local-service socket grants (authority available, not observed connects).
	Sockets []ExternalAccessSocket `json:"sockets,omitempty"`
	// Declared destination strings for context only. Never treated as observed endpoints.
	DeclaredDestinations []string                  `json:"declared_destinations,omitempty"`
	Direct               *ExternalAccessDirect     `json:"direct,omitempty"`
	Detections           []ExternalAccessDetection `json:"detections,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ExternalAccess) MarshalJSON() ([]byte, error) {
	type wire ExternalAccess
	value := wire(v)
	if value.Modes == nil {
		value.Modes = []ExternalAccessMode{}
	}
	return literaljson.Marshal(value)
}

// ExternalAccessDetection
type ExternalAccessDetection struct {
	PackID    string `json:"pack_id"`
	RuleID    string `json:"rule_id"`
	RuleTitle string `json:"rule_title,omitempty"`
	Level     string `json:"level"`
	// Exact action id the winning detection citation is bound to.
	ActionID string `json:"action_id,omitempty"`
}

// ExternalAccessDirect
type ExternalAccessDirect struct {
	Scope ExternalAccessDirectScope `json:"scope"`
	// Fixed unobserved — direct actual destinations are never observed.
	ActualDestinationVisibility ExternalAccessVisibility `json:"actual_destination_visibility"`
}

// ExternalAccessEndpoint
type ExternalAccessEndpoint struct {
	Host      string                  `json:"host"`
	Port      uint16                  `json:"port"`
	Transport ExternalAccessTransport `json:"transport"`
	// Observed endpoints always use observed.
	Visibility   ExternalAccessVisibility `json:"visibility"`
	Decision     ExternalAccessDecision   `json:"decision"`
	AttemptCount int                      `json:"attempt_count"`
	AllowedCount *int                     `json:"allowed_count,omitempty"`
	DeniedCount  *int                     `json:"denied_count,omitempty"`
}

// ExternalAccessSocket
type ExternalAccessSocket struct {
	ApprovedPath string `json:"approved_path"`
	ResolvedPath string `json:"resolved_path"`
	// Grant lifetime scope (for example chat or current_action).
	Scope string `json:"scope"`
	// Fixed observed — the host applied the capability.
	CapabilityVisibility ExternalAccessVisibility `json:"capability_visibility"`
	// Fixed unobserved — the platform sandbox supplies no connect telemetry.
	ConnectionVisibility ExternalAccessVisibility `json:"connection_visibility"`
	// Fixed unobserved — daemon/container inner effects are not observed.
	InnerEffectVisibility ExternalAccessVisibility      `json:"inner_effect_visibility"`
	Authority             ExternalAccessSocketAuthority `json:"authority"`
}

// FeedbackSubject
type FeedbackSubject struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// FileBriefingEvent Revision-keyed briefing update with its result or error.
type FileBriefingEvent struct {
	ProjectID    string                 `json:"project_id"`
	TargetKey    string                 `json:"target_key"`
	AttemptID    string                 `json:"attempt_id"`
	RootID       string                 `json:"root_id"`
	Path         string                 `json:"path"`
	Presentation string                 `json:"presentation"`
	SourceSHA256 string                 `json:"source_sha256"`
	Status       string                 `json:"status"`
	Preview      *FileBriefingPreview   `json:"preview,omitempty"`
	Locations    []FileBriefingLocation `json:"locations,omitempty"`
	Sections     []FileBriefingSection  `json:"sections,omitempty"`
	FallbackText string                 `json:"fallback_text"`
	Truncated    bool                   `json:"truncated"`
	Error        string                 `json:"error,omitempty"`
	UpdatedAt    string                 `json:"updated_at"`
	// Present when the summary has an evidence record.
	EvidenceRef *BriefingEvidenceRef `json:"evidence_ref,omitempty"`
}

// FileBriefingLocation Host-derived declaration location used for exact inline code navigation.
type FileBriefingLocation struct {
	Line int    `json:"line"`
	Name string `json:"name"`
	Kind string `json:"kind,omitempty"`
}

// FileBriefingPreview Deterministic file facts available before AI generation completes.
type FileBriefingPreview struct {
	Language  string `json:"language,omitempty"`
	LineCount int    `json:"line_count"`
}

// FileBriefingRequest Exact file revision to brief; presentation fields are mutually exclusive.
type FileBriefingRequest struct {
	RootID       string `json:"root_id"`
	Path         string `json:"path"`
	Presentation string `json:"presentation"`
	Trigger      string `json:"trigger"`
	// A worker's own copy of the project, for the current presentation.
	WorkspaceKey string `json:"workspace_key,omitempty"`
	// Expected incarnation token for workspace_key.
	ExpectedIncarnation string `json:"expected_incarnation,omitempty"`
	DocumentID          string `json:"document_id,omitempty"`
	DocumentRevision    int    `json:"document_revision,omitempty"`
	// Required for version; the host validates the project, root, and path association.
	VersionID string `json:"version_id,omitempty"`
}

// FileBriefingResponse
type FileBriefingResponse struct {
	TargetKey    string              `json:"target_key"`
	AttemptID    string              `json:"attempt_id"`
	RootID       string              `json:"root_id"`
	Path         string              `json:"path"`
	Presentation string              `json:"presentation"`
	SourceSHA256 string              `json:"source_sha256"`
	Status       string              `json:"status"`
	Preview      FileBriefingPreview `json:"preview"`
	// Bounded declaration inventory supplied to the summarizer; exact unique names may navigate inline.
	Locations []FileBriefingLocation `json:"locations"`
	Sections  []FileBriefingSection  `json:"sections"`
	// Bounded terminal explanation when structured sections are unavailable.
	FallbackText string `json:"fallback_text"`
	Truncated    bool   `json:"truncated"`
	Error        string `json:"error,omitempty"`
	UpdatedAt    string `json:"updated_at"`
	// Present when the summary has an evidence record.
	EvidenceRef *BriefingEvidenceRef `json:"evidence_ref,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v FileBriefingResponse) MarshalJSON() ([]byte, error) {
	type wire FileBriefingResponse
	value := wire(v)
	if value.Locations == nil {
		value.Locations = []FileBriefingLocation{}
	}
	if value.Sections == nil {
		value.Sections = []FileBriefingSection{}
	}
	return literaljson.Marshal(value)
}

// FileBriefingSection
type FileBriefingSection struct {
	Kind FileBriefingSectionKind `json:"kind"`
	Text string                  `json:"text"`
}

// FileEditCheckout Registered Git checkout that holds an edit outside the attached folders, with the attached folder that checkout mirrors and the file's path within it.
type FileEditCheckout struct {
	WorktreeID string `json:"worktree_id"`
	RootID     string `json:"root_id"`
	Path       string `json:"path"`
}

// FileEditPreview
type FileEditPreview struct {
	Path string `json:"path"`
	// Attached folder containing the file. Absent for edits outside attached folders.
	RootID       string            `json:"root_id,omitempty"`
	Checkout     *FileEditCheckout `json:"checkout,omitempty"`
	Reference    FileEditReference `json:"reference"`
	Added        int               `json:"added"`
	Removed      int               `json:"removed"`
	BeforeSHA256 string            `json:"before_sha256"`
	AfterSHA256  string            `json:"after_sha256"`
	Created      bool              `json:"created"`
	Deleted      bool              `json:"deleted"`
}

// FileEditReference
type FileEditReference struct {
	MessageID  string         `json:"message_id"`
	ToolCallID string         `json:"tool_call_id"`
	Source     FileEditSource `json:"source"`
	// Zero-based position in that list.
	Index int `json:"index"`
}

// FileEditSnapshot
type FileEditSnapshot struct {
	// Attached folder containing the file. Absent for edits outside attached folders.
	RootID string `json:"root_id,omitempty"`
	// The write removed the file; its diff has no current file target.
	Deleted  bool              `json:"deleted,omitempty"`
	Path     string            `json:"path"`
	Checkout *FileEditCheckout `json:"checkout,omitempty"`
	Before   *string           `json:"before,omitempty"`
	After    string            `json:"after"`
}

// FileSummariesSettingsResponse
type FileSummariesSettingsResponse struct {
	// Device-wide File summaries switch. When false, briefing requests are rejected, running briefing work is canceled, and stored briefings are deleted.
	Enabled bool `json:"enabled"`
}

// Finding
type Finding struct {
	ID         int64  `json:"id,omitempty"`
	HasBody    bool   `json:"has_body,omitempty"`
	Body       string `json:"body,omitempty"`
	Agent      string `json:"agent"`
	Summary    string `json:"summary"`
	Ref        string `json:"ref,omitempty"`
	RecordedAt string `json:"recorded_at,omitempty"`
}

// FindingAbsence What the host knows about a finding no longer being reported: the coverage the scan that stopped seeing it established, and whether the scanner's execution identity has moved since. Facts, not a verdict — FindingLedgerState reads them into fixed, not_observed, or unverified.
type FindingAbsence struct {
	ObservedAt     time.Time          `json:"observed_at"`
	ScanID         string             `json:"scan_id,omitempty"`
	CoverageStatus ScanCoverageStatus `json:"coverage_status,omitempty"`
	ExecutionMoved bool               `json:"execution_moved"`
}

// FindingExportRequest
type FindingExportRequest struct {
	Format FindingExportFormat       `json:"format"`
	Query  FindingLedgerQueryRequest `json:"query,omitempty"`
}

// FindingIgnore The project's decision about one finding, as the ledger cached it from the ignore file. It never claims the finding is gone: the scanner still reports it, and the entry only says nobody intends to act.
type FindingIgnore struct {
	EntryID string `json:"entry_id"`
	Reason  string `json:"reason,omitempty"`
	// The predicates the entry decided on, so a row can point at its decision without the reader opening the file.
	MatchedOn     string                     `json:"matched_on,omitempty"`
	Justification FindingIgnoreJustification `json:"justification,omitempty"`
	// A calendar day, exclusive.
	ExpiresOn string `json:"expires_on,omitempty"`
	// True for a decision that has lapsed. The finding has already returned to the open list; this is what says why it came back.
	Expired bool `json:"expired,omitempty"`
}

// FindingIgnoreEntry One decision in a project's ignore file. Every predicate is optional and they conjoin: a finding is ignored when it matches all of the ones present. They are host-owned facts wherever the host has one, so a single entry covers every scanner that reports the same thing. An entry naming no predicate is refused.
type FindingIgnoreEntry struct {
	// Assigned by the host; stable so a client can withdraw this entry.
	ID     string `json:"id,omitempty"`
	RootID string `json:"root_id,omitempty"`
	// Repo-relative glob over the finding's primary location. A bare directory covers everything under it.
	Path string      `json:"path,omitempty"`
	Kind FindingKind `json:"kind,omitempty"`
	// Narrows the entry to one engine; empty spans all of them.
	Scanner string `json:"scanner,omitempty"`
	// Engine vocabulary, matched as a glob (`*`, `?`, `[...]`).
	Rule string `json:"rule,omitempty"`
	// Any published id of one vulnerability; matches every alias the host resolved for it.
	Advisory string `json:"advisory,omitempty"`
	// Names exactly one finding.
	Fingerprint   string                     `json:"fingerprint,omitempty"`
	Reason        string                     `json:"reason"`
	Justification FindingIgnoreJustification `json:"justification,omitempty"`
	// A calendar day (YYYY-MM-DD), exclusive.
	ExpiresOn string `json:"expires_on,omitempty"`
}

// FindingIgnoreListResponse
type FindingIgnoreListResponse struct {
	ProjectID string `json:"project_id"`
	// The project overlay file the decisions are written to.
	Path  string              `json:"path"`
	Rules []FindingIgnoreRule `json:"rules"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v FindingIgnoreListResponse) MarshalJSON() ([]byte, error) {
	type wire FindingIgnoreListResponse
	value := wire(v)
	if value.Rules == nil {
		value.Rules = []FindingIgnoreRule{}
	}
	return literaljson.Marshal(value)
}

// FindingIgnoreRule One loaded entry with the provenance a client needs to know whether it can withdraw it. Bundled entries ship with the binary and belong to no project. `id` is the host's key and is always present, so a listing and a ledger row agree about which decision they mean; an entry written by hand without an `id` of its own is keyed by its predicates and is not withdrawable through this API.
type FindingIgnoreRule struct {
	ID      string      `json:"id"`
	RootID  string      `json:"root_id,omitempty"`
	Path    string      `json:"path,omitempty"`
	Kind    FindingKind `json:"kind,omitempty"`
	Scanner string      `json:"scanner,omitempty"`
	// Engine vocabulary, matched as a glob (`*`, `?`, `[...]`).
	Rule          string                     `json:"rule,omitempty"`
	Advisory      string                     `json:"advisory,omitempty"`
	Fingerprint   string                     `json:"fingerprint,omitempty"`
	Reason        string                     `json:"reason"`
	Justification FindingIgnoreJustification `json:"justification,omitempty"`
	ExpiresOn     string                     `json:"expires_on,omitempty"`
	Source        string                     `json:"source"`
	Expired       bool                       `json:"expired,omitempty"`
	// Whether this API can remove the entry. False for bundled entries and for a hand-written one with no id; those are edited in the file.
	Withdrawable bool `json:"withdrawable"`
	// How many of the project's ledger rows the entry covers now.
	Matches int `json:"matches"`
}

// FindingLedgerCounts The project's whole ledger by state, independent of a query's filters, so a filtered page never reads as the project total. The states partition the ledger exactly: every row is counted once. Fixed, not_observed, and unverified stay separate: a bounded pass is not a fix, and folding them together is how a scan gap becomes a clean bill.
type FindingLedgerCounts struct {
	Open        int `json:"open"`
	Reopened    int `json:"reopened"`
	Fixed       int `json:"fixed"`
	NotObserved int `json:"not_observed"`
	Unverified  int `json:"unverified"`
	Ignored     int `json:"ignored"`
}

// FindingLedgerEntry One finding as the project holds it now.
type FindingLedgerEntry struct {
	Finding     SecurityFinding    `json:"finding"`
	State       FindingLedgerState `json:"state"`
	ScannerID   string             `json:"scanner_id"`
	FirstSeenAt time.Time          `json:"first_seen_at"`
	// The newest observation that still stands behind the row: for an open finding, the completion of the scan whose authoritative set holds it; for one that left, the last time a scanner reported it present.
	LastSeenAt   time.Time `json:"last_seen_at"`
	Observations int       `json:"observations"`
	// The run that recorded the row's last event, for drill-down.
	LastScanID string          `json:"last_scan_id,omitempty"`
	Absence    *FindingAbsence `json:"absence,omitempty"`
	Ignore     *FindingIgnore  `json:"ignore,omitempty"`
}

// FindingLedgerQueryRequest
type FindingLedgerQueryRequest struct {
	// Case-insensitive substring over the finding message, rule id, location uri, and advisory ids. A filter over stored fields, not a ranking or a classifier.
	Text       string               `json:"text,omitempty"`
	Levels     []FindingLevel       `json:"levels,omitempty"`
	States     []FindingLedgerState `json:"states,omitempty"`
	ScannerIDs []string             `json:"scanner_ids,omitempty"`
	Kind       string               `json:"kind,omitempty"`
	RuleID     string               `json:"rule_id,omitempty"`
	// Location uri prefix.
	Path        string `json:"path,omitempty"`
	AdvisoryID  string `json:"advisory_id,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	// Hint code (properties.lycaon.hint_code).
	Code              string            `json:"code,omitempty"`
	IntroducedSinceAt *time.Time        `json:"introduced_since_at,omitempty"`
	Sort              FindingLedgerSort `json:"sort,omitempty"`
	Order             string            `json:"order,omitempty"`
	// Opaque pagination cursor.
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// FindingLedgerResponse
type FindingLedgerResponse struct {
	ProjectID string               `json:"project_id"`
	Entries   []FindingLedgerEntry `json:"entries"`
	Counts    FindingLedgerCounts  `json:"counts"`
	// The whole ledger counted by normalized level, every level present including the ones at zero.
	ByLevel    map[string]int `json:"by_level"`
	TotalMatch int            `json:"total_match"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v FindingLedgerResponse) MarshalJSON() ([]byte, error) {
	type wire FindingLedgerResponse
	value := wire(v)
	if value.Entries == nil {
		value.Entries = []FindingLedgerEntry{}
	}
	if value.ByLevel == nil {
		value.ByLevel = map[string]int{}
	}
	return literaljson.Marshal(value)
}

// FindingsDigest
type FindingsDigest struct {
	Findings []Finding `json:"findings"`
	Revision uint64    `json:"revision"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v FindingsDigest) MarshalJSON() ([]byte, error) {
	type wire FindingsDigest
	value := wire(v)
	if value.Findings == nil {
		value.Findings = []Finding{}
	}
	return literaljson.Marshal(value)
}

// FindingsEvent
type FindingsEvent struct {
	Revision uint64 `json:"revision"`
}

// FireWorkflowTransitionRequest
type FireWorkflowTransitionRequest struct {
	ExpectedRevision int64 `json:"expected_revision"`
}

// FolderDetect
type FolderDetect struct {
	Path string `json:"path"`
	// The most recently opened single-root project for this folder, when one exists. Absent when no project covers this folder or when matching projects include additional attached folders.
	ProjectID string `json:"project_id,omitempty"`
	// Existing projects that include this folder as a root, ordered with single-root matches before multi-root matches and most recently opened first within each group.
	Projects []FolderDetectProject `json:"projects,omitempty"`
	// Install choices available before opening the project.
	ExtensionSuggestions *ExtensionSuggestionsResponse `json:"extension_suggestions,omitempty"`
}

// FolderDetectProject
type FolderDetectProject struct {
	ID string `json:"id"`
	// Display name for the project (explicit name or primary folder basename).
	Name  string        `json:"name"`
	Roots []ProjectRoot `json:"roots"`
	// True when the detected folder is the project's only attached root.
	IsSingleRoot bool      `json:"is_single_root"`
	LastOpenedAt time.Time `json:"last_opened_at"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v FolderDetectProject) MarshalJSON() ([]byte, error) {
	type wire FolderDetectProject
	value := wire(v)
	if value.Roots == nil {
		value.Roots = []ProjectRoot{}
	}
	return literaljson.Marshal(value)
}

// FormatSettings Settings in effect under a tool's configuration, in one vocabulary
// across tools: what the configuration declares, else the tool's fixed
// default. A property is omitted when neither gives a value or the tool
// chooses automatically.
type FormatSettings struct {
	// Column the tool keeps lines within.
	LineWidth   int    `json:"line_width,omitempty"`
	IndentStyle string `json:"indent_style,omitempty"`
	// Columns per indentation level; omitted when indent_size_tab is true.
	IndentSize int `json:"indent_size,omitempty"`
	// True when a level is one tab and follows tab_width.
	IndentSizeTab          bool   `json:"indent_size_tab,omitempty"`
	TabWidth               int    `json:"tab_width,omitempty"`
	EndOfLine              string `json:"end_of_line,omitempty"`
	TrimTrailingWhitespace *bool  `json:"trim_trailing_whitespace,omitempty"`
	InsertFinalNewline     *bool  `json:"insert_final_newline,omitempty"`
	Charset                string `json:"charset,omitempty"`
}

// FormatSettingsSource
type FormatSettingsSource struct {
	Tool FormatTool `json:"tool"`
	// Repo-relative configuration files that contributed, nearest first.
	Configs  []string       `json:"configs"`
	Settings FormatSettings `json:"settings"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v FormatSettingsSource) MarshalJSON() ([]byte, error) {
	type wire FormatSettingsSource
	value := wire(v)
	if value.Configs == nil {
		value.Configs = []string{}
	}
	return literaljson.Marshal(value)
}

// FullScanRequest A complete pass of every admitted file by the named scanners, or by every selected scanner when none are named. The only way a full pass starts; automatic scanning is incremental.
type FullScanRequest struct {
	Kind       string   `json:"kind,omitempty"`
	ScannerIDs []string `json:"scanner_ids,omitempty"`
	SessionID  string   `json:"session_id,omitempty"`
}

// FullScanResponse The pass each project root owes, as it stands after the request, and the Security stage overview that already includes it. A request joins an unfinished pass that covers its scanners, widens one that has not started, and otherwise records a new pass.
type FullScanResponse struct {
	Passes   []SecurityFullPass `json:"passes"`
	Overview SecurityOverview   `json:"overview"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v FullScanResponse) MarshalJSON() ([]byte, error) {
	type wire FullScanResponse
	value := wire(v)
	if value.Passes == nil {
		value.Passes = []SecurityFullPass{}
	}
	return literaljson.Marshal(value)
}

// GitBranchEntry
type GitBranchEntry struct {
	Name    string `json:"name"`
	Current bool   `json:"current"`
}

// GitBranchesView
type GitBranchesView struct {
	WorktreeID string           `json:"worktree_id,omitempty"`
	Branches   []GitBranchEntry `json:"branches"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v GitBranchesView) MarshalJSON() ([]byte, error) {
	type wire GitBranchesView
	value := wire(v)
	if value.Branches == nil {
		value.Branches = []GitBranchEntry{}
	}
	return literaljson.Marshal(value)
}

// GitChangeComparisonSource
type GitChangeComparisonSource struct {
	Kind     string `json:"kind"`
	ChangeID string `json:"change_id"`
	Path     string `json:"path"`
	Movement *bool  `json:"movement,omitempty"`
	Parent   *int   `json:"parent,omitempty"`
}

// GitChangesPage
type GitChangesPage struct {
	RepoID     string `json:"repo_id"`
	WorktreeID string `json:"worktree_id,omitempty"`
	Revision   uint64 `json:"revision"`
	// True while a newer generation is loading behind this page. The page still answers for its own revision.
	Refreshing bool           `json:"refreshing"`
	Files      []GitFileEntry `json:"files"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v GitChangesPage) MarshalJSON() ([]byte, error) {
	type wire GitChangesPage
	value := wire(v)
	if value.Files == nil {
		value.Files = []GitFileEntry{}
	}
	return literaljson.Marshal(value)
}

// GitCheckoutRequest
type GitCheckoutRequest struct {
	Branch string `json:"branch"`
	// Create the branch (checkout -b) before switching.
	Create       bool   `json:"create,omitempty"`
	ExpectedHead string `json:"expected_head,omitempty"`
}

// GitCommitMessageResponse
type GitCommitMessageResponse struct {
	WorktreeID string `json:"worktree_id,omitempty"`
	HeadSHA    string `json:"head_sha,omitempty"`
	Message    string `json:"message"`
}

// GitCommitRequest
type GitCommitRequest struct {
	Message string `json:"message"`
	// Paths to stage; all changes are staged when omitted unless staged_only is true.
	Paths []string `json:"paths,omitempty"`
	// Commit only changes already staged in the checkout index.
	StagedOnly bool `json:"staged_only,omitempty"`
	// Explicitly request a signed commit using the user's configured signing identity. Defaults to false (unsigned).
	Sign             bool   `json:"sign,omitempty"`
	ExpectedHead     string `json:"expected_head,omitempty"`
	ExpectedRevision uint64 `json:"expected_revision,omitempty"`
}

// GitDiffStatItem
type GitDiffStatItem struct {
	Path                string  `json:"path"`
	Insertions          int     `json:"insertions"`
	Deletions           int     `json:"deletions"`
	Untracked           bool    `json:"untracked,omitempty"`
	RootID              string  `json:"root_id"`
	RootRelativePath    string  `json:"root_relative_path"`
	OldPath             string  `json:"old_path,omitempty"`
	OldRootID           string  `json:"old_root_id,omitempty"`
	OldRootRelativePath string  `json:"old_root_relative_path,omitempty"`
	BeforeBlobOID       string  `json:"before_blob_oid,omitempty"`
	AfterBlobOID        string  `json:"after_blob_oid,omitempty"`
	AfterSHA256         *string `json:"after_sha256,omitempty"`
}

// GitDiffView
type GitDiffView struct {
	RepoID     string            `json:"repo_id"`
	WorktreeID string            `json:"worktree_id,omitempty"`
	Mode       string            `json:"mode"`
	HeadSHA    string            `json:"head_sha,omitempty"`
	Patch      string            `json:"patch"`
	Files      []GitDiffStatItem `json:"files"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v GitDiffView) MarshalJSON() ([]byte, error) {
	type wire GitDiffView
	value := wire(v)
	if value.Files == nil {
		value.Files = []GitDiffStatItem{}
	}
	return literaljson.Marshal(value)
}

// GitFileEntry
type GitFileEntry struct {
	// Repo-toplevel-relative path of the changed file (exactly what porcelain printed).
	Path string `json:"path"`
	// Two-character porcelain XY status code.
	Status string `json:"status"`
	// Project root that contains this path; empty when the path falls under no project root.
	RootID string `json:"root_id"`
	// Path relative to that project root; empty when root_id is empty.
	RootRelativePath string `json:"root_relative_path"`
	// Previous repo-toplevel-relative path when renamed or copied.
	OldPath string `json:"old_path,omitempty"`
	// Project root containing old_path when renamed or copied.
	OldRootID string `json:"old_root_id,omitempty"`
	// Previous path relative to old_root_id when renamed or copied.
	OldRootRelativePath string `json:"old_root_relative_path,omitempty"`
}

// GitInitRequest
type GitInitRequest struct {
	// Project root in which to initialize a repository.
	RootID string `json:"root_id"`
}

// GitMutationResult
type GitMutationResult struct {
	RepoID     string `json:"repo_id"`
	WorktreeID string `json:"worktree_id,omitempty"`
	HeadSHA    string `json:"head_sha,omitempty"`
	Revision   uint64 `json:"revision"`
	Refreshing bool   `json:"refreshing"`
}

// GitRangeComparisonSource One file across two commits of a root's repository, read from the
// object store. An added or deleted file reads its absent side as absent.
type GitRangeComparisonSource struct {
	Kind   string `json:"kind"`
	RootID string `json:"root_id"`
	// Full commit id; empty compares with the empty tree.
	BeforeCommit string `json:"before_commit"`
	// Full commit id.
	AfterCommit string `json:"after_commit"`
	Path        string `json:"path"`
}

// GitRepoEntry
type GitRepoEntry struct {
	// Derived repository id; omitted when available is false.
	RepoID string `json:"repo_id,omitempty"`
	Label  string `json:"label"`
	// Project root ids this repository contains, in project-roots order.
	RootIDs []string `json:"root_ids"`
	// False for a root inside no repository.
	Available     bool   `json:"available"`
	Branch        string `json:"branch,omitempty"`
	HeadShort     string `json:"head_short,omitempty"`
	Upstream      string `json:"upstream,omitempty"`
	Ahead         int    `json:"ahead"`
	Behind        int    `json:"behind"`
	Dirty         bool   `json:"dirty"`
	StagedCount   int    `json:"staged_count"`
	UnstagedCount int    `json:"unstaged_count"`
	ChangedCount  int    `json:"changed_count"`
	// True while this repository's first status snapshot is loading; count and branch fields are not meaningful until it is false.
	StatusPending bool `json:"status_pending,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v GitRepoEntry) MarshalJSON() ([]byte, error) {
	type wire GitRepoEntry
	value := wire(v)
	if value.RootIDs == nil {
		value.RootIDs = []string{}
	}
	return literaljson.Marshal(value)
}

// GitReposView
type GitReposView struct {
	Repos []GitRepoEntry `json:"repos"`
	// Repository id for the session's active root when available; omitted when the set has no available repository.
	ActiveRepoID string `json:"active_repo_id,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v GitReposView) MarshalJSON() ([]byte, error) {
	type wire GitReposView
	value := wire(v)
	if value.Repos == nil {
		value.Repos = []GitRepoEntry{}
	}
	return literaljson.Marshal(value)
}

// GitStashEntry
type GitStashEntry struct {
	Ref     string `json:"ref"`
	OID     string `json:"oid"`
	Subject string `json:"subject"`
}

// GitStashRequest
type GitStashRequest struct {
	Action         string `json:"action,omitempty"`
	Ref            string `json:"ref,omitempty"`
	ReinstateIndex bool   `json:"reinstate_index,omitempty"`
	ExpectedHead   string `json:"expected_head,omitempty"`
	Message        string `json:"message,omitempty"`
}

// GitStashesView
type GitStashesView struct {
	RepoID     string          `json:"repo_id"`
	WorktreeID string          `json:"worktree_id,omitempty"`
	Stashes    []GitStashEntry `json:"stashes"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v GitStashesView) MarshalJSON() ([]byte, error) {
	type wire GitStashesView
	value := wire(v)
	if value.Stashes == nil {
		value.Stashes = []GitStashEntry{}
	}
	return literaljson.Marshal(value)
}

// GitStatusSummary
type GitStatusSummary struct {
	Available  bool     `json:"available"`
	RepoID     string   `json:"repo_id"`
	WorktreeID string   `json:"worktree_id,omitempty"`
	RootIDs    []string `json:"root_ids"`
	// The published status generation these values come from; zero while the first snapshot loads.
	Revision uint64 `json:"revision"`
	// True while a newer generation is loading behind these values. The values remain usable.
	Refreshing    bool   `json:"refreshing"`
	Branch        string `json:"branch,omitempty"`
	HeadSHA       string `json:"head_sha,omitempty"`
	HeadShort     string `json:"head_short,omitempty"`
	Detached      bool   `json:"detached,omitempty"`
	Upstream      string `json:"upstream,omitempty"`
	Ahead         int    `json:"ahead"`
	Behind        int    `json:"behind"`
	Dirty         bool   `json:"dirty"`
	StagedCount   int    `json:"staged_count"`
	UnstagedCount int    `json:"unstaged_count"`
	ChangedCount  int    `json:"changed_count"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v GitStatusSummary) MarshalJSON() ([]byte, error) {
	type wire GitStatusSummary
	value := wire(v)
	if value.RootIDs == nil {
		value.RootIDs = []string{}
	}
	return literaljson.Marshal(value)
}

// GitWorktreeBindRequest Creates a worktree for a chat in one project repository.
type GitWorktreeBindRequest struct {
	// Repository to bind; must be available in the project's repository set.
	RepoID string `json:"repo_id"`
	// New branch the worktree checks out.
	Branch string `json:"branch"`
}

// GitWorktreeEntry
type GitWorktreeEntry struct {
	WorktreeID        string   `json:"worktree_id"`
	Kind              string   `json:"kind"`
	Path              string   `json:"path"`
	Branch            string   `json:"branch,omitempty"`
	BaseBranch        string   `json:"base_branch,omitempty"`
	HeadSHA           string   `json:"head_sha,omitempty"`
	HeadShort         string   `json:"head_short,omitempty"`
	Detached          bool     `json:"detached"`
	Locked            bool     `json:"locked"`
	LockReason        string   `json:"lock_reason,omitempty"`
	Prunable          bool     `json:"prunable"`
	PruneReason       string   `json:"prune_reason,omitempty"`
	Available         bool     `json:"available"`
	Managed           bool     `json:"managed"`
	IsProjectCheckout bool     `json:"is_project_checkout"`
	BoundToSession    bool     `json:"bound_to_session"`
	CreatedByChat     bool     `json:"created_by_chat"`
	UsedByChat        bool     `json:"used_by_chat"`
	WorkerIDs         []string `json:"worker_ids"`
	LastActivityAt    string   `json:"last_activity_at,omitempty"`
	StatusCached      bool     `json:"status_cached"`
	Dirty             bool     `json:"dirty,omitempty"`
	StagedCount       int      `json:"staged_count,omitempty"`
	UnstagedCount     int      `json:"unstaged_count,omitempty"`
	ChangedCount      int      `json:"changed_count,omitempty"`
	Ahead             int      `json:"ahead,omitempty"`
	Behind            int      `json:"behind,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v GitWorktreeEntry) MarshalJSON() ([]byte, error) {
	type wire GitWorktreeEntry
	value := wire(v)
	if value.WorkerIDs == nil {
		value.WorkerIDs = []string{}
	}
	return literaljson.Marshal(value)
}

// GitWorktreeLandResult Outcome of landing a session branch into the recorded base branch in the project folder. landed false with reason nothing_to_land is success with nothing to do; other reasons are refusals.
type GitWorktreeLandResult struct {
	Landed     bool   `json:"landed"`
	BaseBranch string `json:"base_branch"`
	// Commits merged; zero when landed is false.
	Commits int `json:"commits"`
	// Empty on success. Otherwise one of nothing_to_land, base_missing, base_dirty, base_on_other_branch, base_branch_missing, detached_head, conflict, merge_failed, ignored_files_in_the_way.
	Reason string `json:"reason"`
	// Repo-toplevel-relative paths. The conflicts when reason is conflict; the ignored files the merge would replace when reason is ignored_files_in_the_way.
	Conflicts []string `json:"conflicts"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v GitWorktreeLandResult) MarshalJSON() ([]byte, error) {
	type wire GitWorktreeLandResult
	value := wire(v)
	if value.Conflicts == nil {
		value.Conflicts = []string{}
	}
	return literaljson.Marshal(value)
}

// GitWorktreeView One chat's worktree binding. When bound is false, every other field is absent or zero except session_id. State is absent when unbound.
type GitWorktreeView struct {
	// False means the chat has no worktree.
	Bound      bool   `json:"bound"`
	SessionID  string `json:"session_id"`
	WorktreeID string `json:"worktree_id,omitempty"`
	// The bound repository's derived id.
	RepoID string `json:"repo_id,omitempty"`
	// The repository's label, for copy.
	Label string `json:"label,omitempty"`
	// The session branch checked out in the worktree.
	Branch string `json:"branch,omitempty"`
	// The repository branch recorded at bind time; Land always targets this branch.
	BaseBranch string `json:"base_branch,omitempty"`
	// Absolute worktree path — shown in the stale state and nowhere else.
	Path string `json:"path,omitempty"`
	// Present only when bound: ready when the worktree directory exists; stale when the binding's path is missing.
	State string `json:"state,omitempty"`
	// The worktree has uncommitted changes.
	Dirty bool `json:"dirty"`
	// Commits on the session branch not in base_branch.
	AheadOfBase int `json:"ahead_of_base"`
	// Commits on base_branch not in the session branch.
	BehindBase int `json:"behind_base"`
	// Preflight reason Land can surface even when ahead counts are unavailable.
	LandBlockedReason string `json:"land_blocked_reason,omitempty"`
	CreatedAt         string `json:"created_at,omitempty"`
}

// GitWorktreesView
type GitWorktreesView struct {
	RepoID            string             `json:"repo_id"`
	ProjectCheckoutID string             `json:"project_checkout_id,omitempty"`
	BoundWorktreeID   string             `json:"bound_worktree_id,omitempty"`
	Worktrees         []GitWorktreeEntry `json:"worktrees"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v GitWorktreesView) MarshalJSON() ([]byte, error) {
	type wire GitWorktreesView
	value := wire(v)
	if value.Worktrees == nil {
		value.Worktrees = []GitWorktreeEntry{}
	}
	return literaljson.Marshal(value)
}

// GroundingEvent
type GroundingEvent struct {
	SessionID    string `json:"session_id"`
	Code         string `json:"code"`
	LegID        string `json:"leg_id,omitempty"`
	DelegationID string `json:"delegation_id,omitempty"`
	Escalated    bool   `json:"escalated,omitempty"`
}

// HealthResponse
type HealthResponse struct {
	// ok when the store is open and the server is serving; recovery when this build must not open the store and only restore routes are available.
	Status string `json:"status"`
	// Host/desktop semver (sidecar binary).
	Version string `json:"version"`
	// Monotonic sidecar boot counter; Den reconciles cache when this changes.
	StoreRevision int64 `json:"store_revision"`
	// SQLite baseline marker used by this binary.
	SchemaVersion int `json:"schema_version"`
	// Optional semver the sidecar expects from Den; omit or empty skips skew UX.
	MinDenVersion string `json:"min_den_version,omitempty"`
	// App version that last opened this store before the current boot. Omitted when unchanged (ordinary boot).
	PreviousAppVersion string `json:"previous_app_version,omitempty"`
	// PRAGMA user_version read from the live store when status is recovery. Omitted on ordinary health.
	StoreSchemaVersion int `json:"store_schema_version,omitempty"`
	// Closed reason the store cannot be served. Present when status is recovery. insufficient_space reports a capacity refusal or exhausted storage; storage_unavailable reports an access or I/O failure. Neither implies database corruption.
	RecoveryReason string `json:"recovery_reason,omitempty"`
	// Human-readable sentence matching the recovery reason. Present when status is recovery.
	RecoveryDetail string `json:"recovery_detail,omitempty"`
	// Whether a local recovery snapshot has valid metadata and a supported schema upgrade route. Restore verifies all payload hashes before use. Always false on ordinary health.
	RecoverySnapshotAvailable bool `json:"recovery_snapshot_available"`
	// Free bytes the upgrade and its recovery point need. Present when an insufficient_space preflight refusal has an estimate.
	RecoverySpaceNeededBytes int64 `json:"recovery_space_needed_bytes,omitempty"`
	// Free bytes the volume held when the upgrade was refused. Present when an insufficient_space preflight refusal has an estimate.
	RecoverySpaceAvailableBytes int64 `json:"recovery_space_available_bytes,omitempty"`
	// RFC 3339 UTC creation time of the recovery snapshot when available. Omitted when recovery_snapshot_available is false.
	RecoverySnapshotAt time.Time `json:"recovery_snapshot_at,omitempty"`
}

// HistoryClassUsage
type HistoryClassUsage struct {
	Class string `json:"class"`
	// Uncompressed retained content referenced by this class, deduplicated within the class. SQLite classes count serialized detail fields, excluding row and page overhead. Shared bodies can appear in multiple classes; this is neither exclusive disk allocation nor reclaimable bytes.
	ContentBytes int64 `json:"content_bytes"`
}

// HistoryProtection
type HistoryProtection struct {
	ScopeType string `json:"scope_type"`
	ScopeID   string `json:"scope_id"`
	Protected bool   `json:"protected"`
}

// HistoryPruneCandidate
type HistoryPruneCandidate struct {
	ID               string    `json:"id"`
	Class            string    `json:"class"`
	ProjectID        string    `json:"project_id"`
	CreatedAt        time.Time `json:"created_at"`
	ReclaimableBytes int64     `json:"reclaimable_bytes"`
}

// HistoryPruneResult
type HistoryPruneResult struct {
	RemovedCount int64 `json:"removed_count"`
	// Encoded body bytes whose retained references were released; physical unlink and page reclamation may finish later.
	ReleasedBytes int64 `json:"released_bytes"`
	Complete      bool  `json:"complete"`
	// Authorizes the next batch; absent once pruning is complete.
	PreviewToken string `json:"preview_token,omitempty"`
}

// HistoryRetentionPolicy
type HistoryRetentionPolicy struct {
	Version         int                  `json:"version"`
	Revision        int64                `json:"revision"`
	Suspended       bool                 `json:"suspended"`
	Recordings      HistoryRetentionRule `json:"recordings"`
	Checkpoints     HistoryRetentionRule `json:"checkpoints"`
	SourceRevisions HistoryRetentionRule `json:"source_revisions"`
	ScanDetail      HistoryRetentionRule `json:"scan_detail"`
	ReceiptDetail   HistoryRetentionRule `json:"receipt_detail"`
}

// HistoryRetentionPreview
type HistoryRetentionPreview struct {
	Token                string                  `json:"token"`
	PolicyRevision       int64                   `json:"policy_revision"`
	Candidates           []HistoryPruneCandidate `json:"candidates"`
	EligibleCount        int64                   `json:"eligible_count"`
	ReclaimableBytes     int64                   `json:"reclaimable_bytes"`
	SharedProtectedBytes int64                   `json:"shared_protected_bytes"`
	Complete             bool                    `json:"complete"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v HistoryRetentionPreview) MarshalJSON() ([]byte, error) {
	type wire HistoryRetentionPreview
	value := wire(v)
	if value.Candidates == nil {
		value.Candidates = []HistoryPruneCandidate{}
	}
	return literaljson.Marshal(value)
}

// HistoryRetentionRequest
type HistoryRetentionRequest struct {
	Policy       HistoryRetentionPolicy `json:"policy,omitempty"`
	PreviewToken string                 `json:"preview_token,omitempty"`
}

// HistoryRetentionRule
type HistoryRetentionRule struct {
	Mode       string `json:"mode"`
	MaxAgeDays int64  `json:"max_age_days,omitempty"`
	MaxBytes   int64  `json:"max_bytes,omitempty"`
}

// HistoryStorageLane
type HistoryStorageLane struct {
	ID HistoryStorageLaneId `json:"id"`
	// Retained file bytes, deduplicated within the lane. This is not exclusive filesystem allocation. The upgrade-recovery lane reports zero here because its independent snapshots may share physical extents with live files.
	StoredBytes int64 `json:"stored_bytes"`
	// Uncompressed content bytes where available. For upgrade-recovery, the sum of retained snapshot file lengths, which may share physical disk space and must not be added to a physical storage total.
	LogicalBytes int64 `json:"logical_bytes"`
	SharedBytes  int64 `json:"shared_bytes"`
}

// HistoryStorageStatus
type HistoryStorageStatus struct {
	Policy      HistoryRetentionPolicy `json:"policy"`
	Classes     []HistoryClassUsage    `json:"classes,omitempty"`
	Lanes       []HistoryStorageLane   `json:"lanes"`
	Protections []HistoryProtection    `json:"protections"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v HistoryStorageStatus) MarshalJSON() ([]byte, error) {
	type wire HistoryStorageStatus
	value := wire(v)
	if value.Lanes == nil {
		value.Lanes = []HistoryStorageLane{}
	}
	if value.Protections == nil {
		value.Protections = []HistoryProtection{}
	}
	return literaljson.Marshal(value)
}

// HomeStart The caller's view of one Home submission. IDs appear once their rows are committed; revision increases with every change.
type HomeStart struct {
	LaunchID string `json:"launch_id"`
	// reserved, project_created and session_bound record creation progress. stopped and retired admit no further work; failed carries failure.
	Phase    string `json:"phase"`
	Revision int64  `json:"revision"`
	// Absent for a launch stopped before its PUT.
	Choices       *HomeStartChoices    `json:"choices,omitempty"`
	ProjectID     string               `json:"project_id,omitempty"`
	SessionID     string               `json:"session_id,omitempty"`
	SessionStatus SessionStatus        `json:"session_status,omitempty"`
	FirstPrompt   HomeStartFirstPrompt `json:"first_prompt"`
	Failure       *HomeStartFailure    `json:"failure,omitempty"`
}

// HomeStartCapabilities What a client binds a Home submission to before replaying it. A changed store or person means saved launches belong to another host.
type HomeStartCapabilities struct {
	ProtocolVersion int `json:"protocol_version"`
	// Durable identity of this host store; survives restarts.
	StoreID string `json:"store_id"`
	// The acting person.
	PersonID string `json:"person_id"`
}

// HomeStartChoices Immutable creation choices of one Home submission. The prompt itself is sent separately through the session prompt endpoint.
type HomeStartChoices struct {
	// Initial chat mode. Defaults to Agent.
	Mode *SessionMode `json:"mode,omitempty"`
	// Explicit coordinator provider for the chat.
	ProviderID string `json:"provider_id,omitempty"`
	// Explicit coordinator model for the chat.
	Model string `json:"model,omitempty"`
}

// HomeStartFailure
type HomeStartFailure struct {
	Code string `json:"code"`
	// The same PUT resumes the failed step.
	Resumable bool `json:"resumable"`
}

// HomeStartFirstPrompt
type HomeStartFirstPrompt struct {
	// The only operation that may admit this chat's first prompt.
	OperationID string `json:"operation_id"`
	// A durable prompt receipt exists for operation_id in the bound chat.
	Admitted bool `json:"admitted"`
	// The receipt status once admitted.
	Status string `json:"status,omitempty"`
}

// HostInfo The host a client is connected to, the contract it serves, and who the client is on it. A client reads this before relying on any other route.
type HostInfo struct {
	// Stable identity of this install, derived from its public key. It survives restarts and store resets, and changes only when the host key is replaced.
	HostID string `json:"host_id"`
	// Identifies one running engine instance within this host installation.
	BootID string `json:"boot_id,omitempty"`
	// Ed25519 public key of this host, standard base64 of the 32 key bytes.
	HostPublicKey string `json:"host_public_key"`
	// Host product semver.
	ProductVersion string `json:"product_version"`
	// Host API contract version (MAJOR.MINOR.PATCH). A client built for a different major version must not use the host.
	ContractVersion string `json:"contract_version"`
	Caller          Person `json:"caller"`
	// Facilities the host offers this client, sorted and unique.
	Capabilities []HostCapability `json:"capabilities"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v HostInfo) MarshalJSON() ([]byte, error) {
	type wire HostInfo
	value := wire(v)
	if value.Capabilities == nil {
		value.Capabilities = []HostCapability{}
	}
	return literaljson.Marshal(value)
}

// HostResource
type HostResource struct {
	ID            string                         `json:"id"`
	Family        string                         `json:"family"`
	Label         string                         `json:"label"`
	Category      string                         `json:"category"`
	Description   string                         `json:"description"`
	DocsURL       string                         `json:"docs_url,omitempty"`
	Origin        string                         `json:"origin"`
	Status        HostResourceStatus             `json:"status"`
	HostSupport   HostResourceHostSupport        `json:"host_support"`
	Access        HostResourceAccess             `json:"access"`
	AccessSetting HostResourceAccessSetting      `json:"access_setting"`
	Prompt        HostResourcePromptMode         `json:"prompt"`
	Reason        string                         `json:"reason,omitempty"`
	Surfaces      []HostResourceExecutionSurface `json:"surfaces"`
	Connections   []HostResourceConnection       `json:"connections"`
	CheckedAt     string                         `json:"checked_at"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v HostResource) MarshalJSON() ([]byte, error) {
	type wire HostResource
	value := wire(v)
	if value.Surfaces == nil {
		value.Surfaces = []HostResourceExecutionSurface{}
	}
	if value.Connections == nil {
		value.Connections = []HostResourceConnection{}
	}
	return literaljson.Marshal(value)
}

// HostResourceConnection
type HostResourceConnection struct {
	Mode      HostResourceConnectionMode        `json:"mode"`
	Transport HostResourceLocalServiceTransport `json:"transport,omitempty"`
	Target    string                            `json:"target,omitempty"`
}

// HostResourceDiagnostic
type HostResourceDiagnostic struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// HostResourcesResponse
type HostResourcesResponse struct {
	Version         int                      `json:"version"`
	Resources       []HostResource           `json:"resources"`
	Diagnostics     []HostResourceDiagnostic `json:"diagnostics"`
	UserCatalogPath string                   `json:"user_catalog_path"`
	CheckedAt       string                   `json:"checked_at"`
	Fingerprint     string                   `json:"fingerprint"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v HostResourcesResponse) MarshalJSON() ([]byte, error) {
	type wire HostResourcesResponse
	value := wire(v)
	if value.Resources == nil {
		value.Resources = []HostResource{}
	}
	if value.Diagnostics == nil {
		value.Diagnostics = []HostResourceDiagnostic{}
	}
	return literaljson.Marshal(value)
}

// HostSecretRedactionMeta Host-recorded provenance for spans replaced in this message copy. Presence is authoritative; literal marker text in content is not a redaction signal. Every replacement in this copy is listed, so a client renders from the list rather than by searching content, and the list describes this copy alone rather than accumulating across projections of one message.
type HostSecretRedactionMeta struct {
	Spans []RedactedSpan `json:"spans"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v HostSecretRedactionMeta) MarshalJSON() ([]byte, error) {
	type wire HostSecretRedactionMeta
	value := wire(v)
	if value.Spans == nil {
		value.Spans = []RedactedSpan{}
	}
	return literaljson.Marshal(value)
}

// IndexWarmingMeta
type IndexWarmingMeta struct {
	Trigger    IndexWarmingTrigger  `json:"trigger"`
	Tier       IndexWarmingTier     `json:"tier,omitempty"`
	Topic      string               `json:"topic,omitempty"`
	Hosts      []string             `json:"hosts,omitempty"`
	Pages      int                  `json:"pages,omitempty"`
	DurationMs int64                `json:"duration_ms,omitempty"`
	SkipKind   IndexWarmingSkipKind `json:"skip_kind,omitempty"`
	SkipReason string               `json:"skip_reason,omitempty"`
}

// InheritedContentReviewRule
type InheritedContentReviewRule struct {
	Rule ContentReviewRule `json:"rule"`
	// The settings layer that holds the rule.
	Origin string `json:"origin"`
	// Host path of the file that holds a global rule.
	File string `json:"file,omitempty"`
}

// InvocationEvidence
type InvocationEvidence struct {
	Kind     string `json:"kind"`
	Ref      string `json:"ref,omitempty"`
	OwnerRef string `json:"owner_ref,omitempty"`
}

// InvocationFailure Typed terminal outcome for any invocation that did not complete.
type InvocationFailure struct {
	Code      string `json:"code"`
	Class     string `json:"class"`
	Retryable bool   `json:"retryable"`
	OwnerRef  string `json:"owner_ref,omitempty"`
	// Subsystem-owner facts explaining the failure.
	Details map[string]any `json:"details,omitempty"`
}

// InvocationIsolation Typed isolation outcome from the generic invocation boundary. It does not replace the selected subsystem owner and may accompany either a completed attempted effect or a pre-owner rejection.
type InvocationIsolation struct {
	Code        string `json:"code"`
	Disposition string `json:"disposition"`
}

// InvocationReceipt
type InvocationReceipt struct {
	ID             string           `json:"id"`
	Tool           string           `json:"tool"`
	ToolCallID     string           `json:"tool_call_id"`
	ContractDigest string           `json:"contract_digest"`
	ArgsDigest     string           `json:"args_digest"`
	Owner          string           `json:"owner"`
	Lifecycle      string           `json:"lifecycle"`
	Reversibility  string           `json:"reversibility"`
	EvidencePolicy string           `json:"evidence_policy"`
	RecoveryPolicy string           `json:"recovery_policy"`
	Status         InvocationStatus `json:"status"`
	// Whether the tool ran. Null means the host does not know, because the call was interrupted after it was given to the tool.
	Invoked   *bool                `json:"invoked"`
	Evidence  InvocationEvidence   `json:"evidence"`
	Failure   *InvocationFailure   `json:"failure,omitempty"`
	Isolation *InvocationIsolation `json:"isolation,omitempty"`
	// Source revision recorded when this invocation settled; a content digest for verification checks, or a host worktree generation for other tools.
	SourceRevision string `json:"source_revision,omitempty"`
	// SHA-256 identity of the workspace root, without exposing its local path.
	SourceRootDigest string `json:"source_root_digest,omitempty"`
	// Terminal verdict stated by a command or verify subsystem owner, bound to source_revision. Absent for every other tool and for a launch that had not exited. This is the fact that discharges a source verification obligation; the result body never is.
	SourceVerdict string     `json:"source_verdict,omitempty"`
	StartedAt     time.Time  `json:"started_at"`
	SettledAt     *time.Time `json:"settled_at,omitempty"`
}

// InvocationReceiptList
type InvocationReceiptList struct {
	Invocations []InvocationReceipt `json:"invocations"`
	NextCursor  string              `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v InvocationReceiptList) MarshalJSON() ([]byte, error) {
	type wire InvocationReceiptList
	value := wire(v)
	if value.Invocations == nil {
		value.Invocations = []InvocationReceipt{}
	}
	return literaljson.Marshal(value)
}

// KeepWatchRequest
type KeepWatchRequest struct {
	Name       string           `json:"name,omitempty"`
	Prompt     string           `json:"prompt,omitempty"`
	Conditions []WatchCondition `json:"conditions,omitempty"`
	// Clear the replacement gate. Do not send a gate with this option.
	ClearGate     bool                 `json:"clear_gate,omitempty"`
	Gate          *WatchGate           `json:"gate,omitempty"`
	MinGapMinutes *int                 `json:"min_gap_minutes,omitempty"`
	Target        *StandingWatchTarget `json:"target,omitempty"`
	// A registered workflow id, optionally pinned as id@version, or the DefaultWorkflowId value for the chat's default workflow.
	WorkflowID           string  `json:"workflow_id,omitempty"`
	ModelID              *string `json:"model_id,omitempty"`
	RunSpendLimitNanoUsd *int64  `json:"run_spend_limit_nano_usd,omitempty"`
	AllowUnpriced        *bool   `json:"allow_unpriced,omitempty"`
	DailyRunCap          *int    `json:"daily_run_cap,omitempty"`
	TimeZone             string  `json:"time_zone,omitempty"`
	// Required when replacing a standing watch. Use the revision reviewed by the person.
	Revision int `json:"revision,omitempty"`
	// Explicitly enable and take ownership of a disabled replacement. Only valid for a disabled watch.
	Enable *bool `json:"enable,omitempty"`
}

// KeepWatchResponse
type KeepWatchResponse struct {
	StandingWatch StandingWatch     `json:"standing_watch"`
	Receipt       AgentWatchReceipt `json:"receipt"`
}

// LLMCallEvent
type LLMCallEvent struct {
	CallID string `json:"call_id"`
	// Session whose coordinator turn this call belongs to. The event stream is project-scoped, so clients must attribute activity by this id rather than by whichever session they currently display.
	SessionID       string                   `json:"session_id"`
	Provider        string                   `json:"provider"`
	Model           string                   `json:"model"`
	Status          LLMCallStatus            `json:"status"`
	Tokens          LLMTokenCounts           `json:"tokens"`
	CoordinatorLoop *CoordinatorLoopProgress `json:"coordinator_loop,omitempty"`
	// 1-based index of the attempt now running. Present only while the call is being retried, so a rate-limited provider is distinguishable from a slow one; the first attempt omits it. Republished on the same call_id with status active.
	Attempt int `json:"attempt,omitempty"`
	// The initial request plus every retry the provider policy allows.
	MaxAttempts int `json:"max_attempts,omitempty"`
	// Backoff slept before this attempt, in milliseconds.
	RetryWaitMs int64          `json:"retry_wait_ms,omitempty"`
	RetryReason LLMRetryReason `json:"retry_reason,omitempty"`
	// How long the previous attempt went unanswered after its request was delivered, in milliseconds. Present only with retry_reason silent. This is the number that separates a slow model from a stalled one: both look identical while a turn is open, and only this says which.
	SilenceMs int64 `json:"silence_ms,omitempty"`
	// Monotonic host-assigned sequence within epoch so clients can reject stale or out-of-order deliveries.
	Seq int64 `json:"seq,omitempty"`
	// Opaque host publisher instance identifier scoping seq across host restarts. A changed epoch resets client sequence watermarks.
	Epoch     string           `json:"epoch,omitempty"`
	WaitPhase LLMCallWaitPhase `json:"wait_phase,omitempty"`
	// Host UTC timestamp when the logical model call began. Preserved across retry attempts and reconnect snapshots.
	StartedAt *time.Time `json:"started_at,omitempty"`
	// Host UTC timestamp for the next scheduled retry attempt during capacity_backoff or timed backoff. Client countdowns format this timestamp only and never assert a send when it reaches zero.
	NextRetryAt *time.Time `json:"next_retry_at,omitempty"`
	// Actual request writes observed on the wire so far for this logical call. A scheduled retry does not increment writes until its send occurs.
	Writes int `json:"writes,omitempty"`
	// 1-based ordinal of a future attempt scheduled during backoff before its request write occurs.
	ScheduledAttempt int                  `json:"scheduled_attempt,omitempty"`
	TerminalCause    LLMCallTerminalCause `json:"terminal_cause,omitempty"`
	// True on a terminal failure when a request was written on the wire without receiving response headers.
	UncertainDelivery bool `json:"uncertain_delivery,omitempty"`
}

// LLMTokenCounts
type LLMTokenCounts struct {
	Prompt              int `json:"prompt,omitempty"`
	Completion          int `json:"completion,omitempty"`
	Total               int `json:"total,omitempty"`
	ContextWindow       int `json:"context_window,omitempty"`
	CompactionThreshold int `json:"compaction_threshold,omitempty"`
}

// LaunchBlueprintRequest
type LaunchBlueprintRequest struct {
	TargetWorkflowID string `json:"target_workflow_id,omitempty"`
	// When true, copy the source blueprint into a fresh draft and open a session without starting the workflow run. Den arms the catalog recipe; the next composer send starts the run bound to the seed.
	DeferStart bool `json:"defer_start,omitempty"`
}

// LaunchBlueprintResponse
type LaunchBlueprintResponse struct {
	SessionID string `json:"session_id"`
	// Omitted when defer_start seeded without starting a run.
	WorkflowRunID string `json:"workflow_run_id,omitempty"`
	// UUID of the seeded blueprint copy.
	BlueprintID string `json:"blueprint_id"`
}

// LeaveEditorDocumentRequest
type LeaveEditorDocumentRequest struct {
	ClientID    string `json:"client_id"`
	Incarnation string `json:"incarnation"`
}

// LocalDataBucketStatus
type LocalDataBucketStatus struct {
	ID      LocalDataBucketId `json:"id"`
	Present bool              `json:"present"`
	// Whether the host makes this content again after it is cleared. Clearing any other group loses it.
	Rebuildable bool `json:"rebuildable"`
	// Best-effort on-disk size; may be omitted when unknown
	Bytes int64 `json:"bytes,omitempty"`
	// Recorded entries on an absent volume or whose folder cannot be measured right now; not in bytes, and left alone by clearing
	UnavailableEntries int64 `json:"unavailable_entries,omitempty"`
}

// LocalDataClearRequest
type LocalDataClearRequest struct {
	Buckets []LocalDataBucketId `json:"buckets,omitempty"`
}

// LocalDataClearResponse
type LocalDataClearResponse struct {
	Results []LocalDataClearResult `json:"results"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v LocalDataClearResponse) MarshalJSON() ([]byte, error) {
	type wire LocalDataClearResponse
	value := wire(v)
	if value.Results == nil {
		value.Results = []LocalDataClearResult{}
	}
	return literaljson.Marshal(value)
}

// LocalDataClearResult
type LocalDataClearResult struct {
	ID   LocalDataBucketId `json:"id"`
	OK   bool              `json:"ok"`
	Code ApiErrorCode      `json:"code,omitempty"`
	// Host copy when ok is false; branch on code.
	Message string `json:"message,omitempty"`
}

// LocalDataStatus
type LocalDataStatus struct {
	Buckets []LocalDataBucketStatus `json:"buckets"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v LocalDataStatus) MarshalJSON() ([]byte, error) {
	type wire LocalDataStatus
	value := wire(v)
	if value.Buckets == nil {
		value.Buckets = []LocalDataBucketStatus{}
	}
	return literaljson.Marshal(value)
}

// LocalGenerationRepairResult
type LocalGenerationRepairResult struct {
	OK     bool                  `json:"ok"`
	Status LocalGenerationStatus `json:"status"`
}

// LocalGenerationStatus
type LocalGenerationStatus struct {
	State LocalRuntimeState `json:"state"`
	// Available recovery action selected from host facts.
	RecoveryAction string `json:"recovery_action"`
	// Diagnostic detail; recovery_action supplies the available action.
	Detail string `json:"detail,omitempty"`
	// Authenticated revision held by the admitted model process.
	Revision string `json:"revision,omitempty"`
	// Admitted context capacity of the ready process.
	ContextTokens int `json:"context_tokens,omitempty"`
	// Memory named in local model requirements on this generation host.
	MemoryKind     string                   `json:"memory_kind,omitempty"`
	SelectionState LocalModelSelectionState `json:"selection_state,omitempty"`
	SelectedModel  string                   `json:"selected_model,omitempty"`
	TargetModel    string                   `json:"target_model,omitempty"`
	// Current phase of an active model installation.
	TransferPhase   string `json:"transfer_phase,omitempty"`
	DownloadedBytes int    `json:"downloaded_bytes,omitempty"`
	TotalBytes      int    `json:"total_bytes,omitempty"`
	// This installation was packaged with an explicitly selected offline tier.
	OfflineInstaller bool `json:"offline_installer,omitempty"`
	// Tier contained in the packaged offline seed.
	SeedModel       string           `json:"seed_model,omitempty"`
	SeedAvailable   bool             `json:"seed_available,omitempty"`
	AvailableModels []LocalModelTier `json:"available_models,omitempty"`
}

// LocalModelSelectionRequest
type LocalModelSelectionRequest struct {
	Model string `json:"model"`
	// Use the packaged offline seed for the requested tier.
	PackagedSeed bool   `json:"packaged_seed,omitempty"`
	BundlePath   string `json:"bundle_path,omitempty"`
}

// LocalModelTier
type LocalModelTier struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	// Short guidance for choosing this tier.
	Description       string `json:"description"`
	DownloadBytes     int    `json:"download_bytes"`
	MinMemoryBytes    int    `json:"min_memory_bytes"`
	Eligible          bool   `json:"eligible"`
	Recommended       bool   `json:"recommended"`
	DownloadAvailable bool   `json:"download_available"`
}

// LockVaultRequest
type LockVaultRequest struct {
	Reason string `json:"reason"`
}

// LockVaultResponse
type LockVaultResponse struct {
	// Chats whose unlock ended.
	Locked int `json:"locked"`
}

// LogDigest
type LogDigest struct {
	Format      LogFormat            `json:"format"`
	RecordCount int                  `json:"record_count"`
	ParsedCount int                  `json:"parsed_count"`
	TimeSpan    *LogDigestTimeSpan   `json:"time_span,omitempty"`
	Fields      []LogDigestFieldStat `json:"fields,omitempty"`
	Facets      []LogDigestFacet     `json:"facets,omitempty"`
	Clusters    []LogDigestCluster   `json:"clusters,omitempty"`
	Truncated   bool                 `json:"truncated"`
}

// LogDigestCluster
type LogDigestCluster struct {
	Template  string `json:"template"`
	Count     int    `json:"count"`
	Severity  string `json:"severity,omitempty"`
	FirstLine int    `json:"first_line"`
	LastLine  int    `json:"last_line"`
}

// LogDigestFacet
type LogDigestFacet struct {
	Key    string                `json:"key"`
	Values []LogDigestFacetValue `json:"values"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v LogDigestFacet) MarshalJSON() ([]byte, error) {
	type wire LogDigestFacet
	value := wire(v)
	if value.Values == nil {
		value.Values = []LogDigestFacetValue{}
	}
	return literaljson.Marshal(value)
}

// LogDigestFacetValue
type LogDigestFacetValue struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

// LogDigestFieldStat
type LogDigestFieldStat struct {
	Key      string `json:"key"`
	Coverage int    `json:"coverage_pct"`
}

// LogDigestTimeSpan
type LogDigestTimeSpan struct {
	StartAt string `json:"start_at"`
	EndAt   string `json:"end_at"`
}

// LoopbackListenerFact Host-observed loopback listener attribution for an http_request whose first hop connected to a loopback address.
type LoopbackListenerFact struct {
	Kind               LoopbackHolderKind          `json:"kind,omitempty"`
	Address            string                      `json:"address,omitempty"`
	ConnectedAddress   string                      `json:"connected_address,omitempty"`
	PID                int                         `json:"pid,omitempty"`
	ProcessName        string                      `json:"process_name,omitempty"`
	SessionID          string                      `json:"session_id,omitempty"`
	SessionTitle       string                      `json:"session_title,omitempty"`
	ProjectID          string                      `json:"project_id,omitempty"`
	ProjectName        string                      `json:"project_name,omitempty"`
	Handle             string                      `json:"handle,omitempty"`
	Command            string                      `json:"command,omitempty"`
	Background         bool                        `json:"background,omitempty"`
	ContainerID        string                      `json:"container_id,omitempty"`
	ContainerName      string                      `json:"container_name,omitempty"`
	Ambiguous          bool                        `json:"ambiguous,omitempty"`
	Replaced           bool                        `json:"replaced,omitempty"`
	Holders            []LoopbackListenerHolder    `json:"holders,omitempty"`
	ContainerMismatch  bool                        `json:"container_mismatch,omitempty"`
	PublishedContainer *LoopbackPublishedContainer `json:"published_container,omitempty"`
	Description        string                      `json:"description,omitempty"`
}

// LoopbackListenerHolder
type LoopbackListenerHolder struct {
	Kind          LoopbackHolderKind `json:"kind"`
	Address       string             `json:"address,omitempty"`
	PID           int                `json:"pid,omitempty"`
	ProcessName   string             `json:"process_name,omitempty"`
	SessionID     string             `json:"session_id,omitempty"`
	SessionTitle  string             `json:"session_title,omitempty"`
	ProjectID     string             `json:"project_id,omitempty"`
	ProjectName   string             `json:"project_name,omitempty"`
	Handle        string             `json:"handle,omitempty"`
	Command       string             `json:"command,omitempty"`
	Background    bool               `json:"background,omitempty"`
	ContainerID   string             `json:"container_id,omitempty"`
	ContainerName string             `json:"container_name,omitempty"`
}

// LoopbackPublishedContainer
type LoopbackPublishedContainer struct {
	ContainerID   string `json:"container_id,omitempty"`
	ContainerName string `json:"container_name,omitempty"`
	HostIP        string `json:"host_ip,omitempty"`
	HostPort      int    `json:"host_port"`
	LoopbackOnly  bool   `json:"loopback_only,omitempty"`
}

// MakeProjectSourceEditableRequest Human request to add owner-write permission to the exact file bytes shown in the editor.
type MakeProjectSourceEditableRequest struct {
	// Root-relative path of the existing regular file.
	Path string `json:"path"`
	// Attached root that contains the file.
	RootID string `json:"root_id"`
	// Worker workspace selector; always refused with 403 source_read_only.
	WorkspaceKey string `json:"workspace_key,omitempty"`
	// SHA-256 from the matching source read; stale bytes are refused with 409 source_write_conflict.
	BaseSHA256 string `json:"base_sha256"`
}

// MakeProjectSourceEditableResponse Completed owner-write permission transition.
type MakeProjectSourceEditableResponse struct {
	Path   string `json:"path"`
	RootID string `json:"root_id"`
	// Permission bits before the transition.
	PreviousMode uint32 `json:"previous_mode"`
	// Permission bits after adding owner-write.
	Mode uint32 `json:"mode"`
	// True when the resulting mode grants owner-write.
	Writable bool `json:"writable"`
}

// ManagedApprovalRule
type ManagedApprovalRule struct {
	Category ApprovalCategory  `json:"category"`
	Pattern  string            `json:"pattern"`
	Effect   ApprovalEffect    `json:"effect"`
	UnitID   string            `json:"unit_id"`
	PackID   string            `json:"pack_id"`
	Scope    ApprovalRuleScope `json:"scope"`
}

// ManagedSecret Metadata for protected material. Ordinary reads are value-free. A person using the installed desktop app may reveal the current value through fresh, challenge-bound operating-system authentication.
type ManagedSecret struct {
	// Provider-safe token accepted by supported outbound agent tools.
	Reference string `json:"reference"`
	// The chat whose agents may spend chat-scoped material; absent for project scope. Scope decides who may spend a capability, never how long it lives: only an explicit revoke ends one.
	ChatSessionID *string `json:"chat_session_id,omitempty"`
	// Title of the owning chat while it exists and has one.
	ChatTitle string `json:"chat_title,omitempty"`
	// True when the owning chat was deleted. The capability stays active for people to reveal, replace, promote, or revoke; no agent can spend it, because no chat can see it.
	ChatDeleted bool   `json:"chat_deleted,omitempty"`
	Name        string `json:"name"`
	// Shell variable name bound in `command` programs for this secret. Absent for cookie and token jars.
	Variable string `json:"variable,omitempty"`
	Purpose  string `json:"purpose,omitempty"`
	Scope    string `json:"scope"`
	// How the capability was created. This is immutable provenance, not a claim about where the current stored value lives or whether an external credential still matches it. `file_marked` means a person marked a value in a project file; `composer_marked` means a person protected selected draft text for a chat; `settings_entered` means a person typed a value into project settings. File marks and settings entries are project acts; composer marks initially take chat scope. `cookie_jar` means the host stored the cookies an agent's own `http_request` calls received under a named jar; every cookie value in it is screened like any other managed value. `token_jar` is the same for tokens `http_request` captured from responses.
	Origin string `json:"origin"`
	// Who supplied the current value, recorded in the encrypted vault when the bytes entered. `person` means a person gave the value to Painted Wolf Code, which may hold the only copy, or chose to hold a value the host generated: revealing it or handing it to any file, process, service, or MCP server needs that person's verified presence on this device. `file` means a person marked bytes already in a project file, which governs them. `chat` means the host generated the value for one chat, which alone has held it. `host` means the host generated or captured the value for the agent's work beyond one chat. Absent when no value is readable.
	Custody string `json:"custody,omitempty"`
	// Present only for generated material.
	Format string `json:"format,omitempty"`
	// Present only for generated material.
	EntropyBits int64  `json:"entropy_bits,omitempty"`
	CreatedAt   string `json:"created_at"`
	// After this time the agent may no longer substitute the capability. Authenticated human reveal remains available for recovery. The protected bytes remain available for screening, and this deadline does not alter an external credential or a project file.
	AgentUseEndsAt *string `json:"agent_use_ends_at,omitempty"`
	// `revoked` is terminal and no administration reaches it. `agent_use_expired` means its agent-use deadline passed; a new deadline revives it. `unavailable` has metadata but no readable bytes, and supplying a value again restores it under the same reference.
	State string `json:"state"`
	// Counts stored values, not edits. Starts at 1 and rises with each stored-value replacement while the reference stays the same. Zero means no readable value was ever recorded.
	Version int64 `json:"version"`
	// When the current protected value replaced its predecessor; absent before the first replacement.
	ValueReplacedAt *string `json:"value_replaced_at,omitempty"`
	// Most recent substitution attempt, refusals included; absent when the reference has never reached a tool call.
	LastUsedAt *string `json:"last_used_at,omitempty"`
	// Substitution attempts inside the bounded history window, refusals included.
	UseCount int64 `json:"use_count"`
	// Most recent successful authenticated human reveal; absent when never revealed.
	LastRevealedAt *string `json:"last_revealed_at,omitempty"`
	// Successful authenticated human reveals retained for this capability.
	RevealCount int64 `json:"reveal_count"`
}

// ManagedSecretList
type ManagedSecretList struct {
	Secrets []ManagedSecret `json:"secrets"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ManagedSecretList) MarshalJSON() ([]byte, error) {
	type wire ManagedSecretList
	value := wire(v)
	if value.Secrets == nil {
		value.Secrets = []ManagedSecret{}
	}
	return literaljson.Marshal(value)
}

// ManagedSecretRevealChallenge One short-lived request for native user-presence authentication. The proof payload is opaque canonical bytes; the native shell signs it only after the operating system verifies the device user.
type ManagedSecretRevealChallenge struct {
	ChallengeID string `json:"challenge_id"`
	// Base64url without padding of the exact bytes the native shell signs.
	ProofPayload string `json:"proof_payload"`
	// Host-authored reason shown by the operating-system authentication prompt.
	Prompt    string `json:"prompt"`
	Version   int64  `json:"version"`
	ExpiresAt string `json:"expires_at"`
}

// ManagedSecretRevealResponse The current value after successful operating-system authentication. The response body is categorically withheld from debug capture. Den does not persist the value, emit it as an event, or make it available to agent tools.
type ManagedSecretRevealResponse struct {
	SecretValue   string `json:"secret_value"`
	Version       int64  `json:"version"`
	RevealedAt    string `json:"revealed_at"`
	RemaskAfterMs int64  `json:"remask_after_ms"`
}

// ManagedSecretUse One recorded attempt to substitute a reference into a tool call. Carries what the host decided and who asked, never the value and never the argument the value was going into.
type ManagedSecretUse struct {
	// Invocation identity shared with authorization history; absent for non-tool resolution.
	ToolCallID string `json:"tool_call_id,omitempty"`
	// Delivery to the local executor or transport. A handoff does not imply process startup, network delivery, or successful authentication. Pending means no terminal observation was recorded.
	Delivery string `json:"delivery"`
	UsedAt   string `json:"used_at"`
	ToolName string `json:"tool_name"`
	// `resolved` means the host substituted the value. Other outcomes are refusals.
	Outcome string `json:"outcome"`
	// Stored value the attempt reached; absent when it was refused before one was read.
	Version       int64  `json:"version,omitempty"`
	SessionID     string `json:"session_id,omitempty"`
	ChatSessionID string `json:"chat_session_id,omitempty"`
	// Recipients the release that handed the value off reviewed; empty until one did.
	Recipients []ManagedSecretUseRecipient `json:"recipients,omitempty"`
	// The unlock a value a person stored left under; the person verified presence to open it for this chat. Absent for other values and for uses that did not leave.
	UnlockID string `json:"unlock_id,omitempty"`
}

// ManagedSecretUseList A bounded rolling window of recent uses, newest first. Not a permanent ledger.
type ManagedSecretUseList struct {
	Uses []ManagedSecretUse `json:"uses"`
	// Opaque cursor for the next page of secret uses; empty or omitted at the end.
	NextCursor string `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ManagedSecretUseList) MarshalJSON() ([]byte, error) {
	type wire ManagedSecretUseList
	value := wire(v)
	if value.Uses == nil {
		value.Uses = []ManagedSecretUse{}
	}
	return literaljson.Marshal(value)
}

// ManagedSecretUseRecipient
type ManagedSecretUseRecipient struct {
	Label   string `json:"label"`
	Surface string `json:"surface"`
}

// McpCheckResponse
type McpCheckResponse struct {
	Providers []McpCheckRow `json:"providers"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v McpCheckResponse) MarshalJSON() ([]byte, error) {
	type wire McpCheckResponse
	value := wire(v)
	if value.Providers == nil {
		value.Providers = []McpCheckRow{}
	}
	return literaljson.Marshal(value)
}

// McpCheckRow
type McpCheckRow struct {
	// The provider the row checks; absent for a refused overlay row that named no id.
	ProviderID string            `json:"provider_id,omitempty"`
	Status     McpCheckRowStatus `json:"status"`
	// Catalog code when the row failed a trust gate or sync.
	Code   string      `json:"code,omitempty"`
	Notice *NoticeCopy `json:"notice,omitempty"`
}

// McpOAuthCancelRequest
type McpOAuthCancelRequest struct {
	// Pending authorization to cancel; newer attempts and saved credentials are unaffected.
	State string `json:"state"`
}

// McpOAuthCompleteRequest
type McpOAuthCompleteRequest struct {
	// Single-use, PKCE-bound authorization code from the provider redirect.
	Code string `json:"code"`
	// Opaque CSRF value from the authorization request, echoed by the provider.
	State string `json:"state"`
}

// McpOAuthStartResponse
type McpOAuthStartResponse struct {
	// Authorization endpoint URL (open in system browser).
	AuthorizeURL string `json:"authorize_url"`
	// Opaque CSRF value bound to this authorization. Echoed back on the redirect and required by the manual completion path.
	State string `json:"state"`
	// Loopback URL the host is listening on for this authorization (RFC 8252 §7.3, ephemeral port). The redirect completes the exchange on its own; oauth/complete is the fallback for an authorization server that will not redirect to loopback.
	RedirectURI string `json:"redirect_uri,omitempty"`
}

// McpProvider
type McpProvider struct {
	ID          string           `json:"id"`
	Enabled     bool             `json:"enabled"`
	Class       McpProviderClass `json:"class"`
	ToolLoading McpToolLoading   `json:"tool_loading"`
	Transport   string           `json:"transport,omitempty"`
	// Catalog layer that last set url or command. Rejected trust rows use the layer that attempted the bad overlay; last_error holds the reason code.
	ConnectionSource string            `json:"connection_source,omitempty"`
	Status           McpProviderStatus `json:"status,omitempty"`
	// Catalog code for the most recent sync failure or RejectedRow reason.
	LastError string `json:"last_error,omitempty"`
	// Rendered copy for `last_error`.
	Notice    *NoticeCopy `json:"notice,omitempty"`
	ToolCount *int        `json:"tool_count,omitempty"`
	// Distro workflow profile names referencing this provider (display only).
	Profiles []string `json:"profiles,omitempty"`
	// Present when listing with project_id. default inherits device enablement; override is set in the project overlay.
	Source  string   `json:"source,omitempty"`
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	// Canonical HTTP URL after host inference. A host:port without a scheme is stored as http:// on loopback and https:// otherwise.
	URL string `json:"url,omitempty"`
	// True when a static token is stored (value never returned).
	TokenPresent bool `json:"token_present,omitempty"`
	// True when static HTTP headers are stored (values never returned).
	HeadersPresent bool `json:"headers_present,omitempty"`
	// True when stdio env map has keys (values never returned).
	EnvPresent bool `json:"env_present,omitempty"`
	// True when MCP OAuth tokens are present.
	SignedIn bool `json:"signed_in,omitempty"`
	// Bundled recipe id this row was added from. Empty for Custom.
	Recipe string        `json:"recipe,omitempty"`
	Auth   McpRecipeAuth `json:"auth,omitempty"`
	// Recipe-supplied label for the static token field.
	CredentialLabel string            `json:"credential_label,omitempty"`
	CredentialHint  string            `json:"credential_hint,omitempty"`
	DocsURL         string            `json:"docs_url,omitempty"`
	CredentialWire  McpCredentialWire `json:"credential_wire,omitempty"`
	// Header name when credential_wire is header.
	CredentialHeader string `json:"credential_header,omitempty"`
}

// McpProviderListResponse
type McpProviderListResponse struct {
	Providers []McpProvider `json:"providers"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v McpProviderListResponse) MarshalJSON() ([]byte, error) {
	type wire McpProviderListResponse
	value := wire(v)
	if value.Providers == nil {
		value.Providers = []McpProvider{}
	}
	return literaljson.Marshal(value)
}

// McpRecipe
type McpRecipe struct {
	ID               string            `json:"id"`
	Label            string            `json:"label"`
	Hint             string            `json:"hint,omitempty"`
	DocsURL          string            `json:"docs_url,omitempty"`
	URL              string            `json:"url,omitempty"`
	Command          string            `json:"command,omitempty"`
	Args             []string          `json:"args,omitempty"`
	Auth             McpRecipeAuth     `json:"auth"`
	CredentialLabel  string            `json:"credential_label,omitempty"`
	CredentialHint   string            `json:"credential_hint,omitempty"`
	CredentialWire   McpCredentialWire `json:"credential_wire,omitempty"`
	CredentialHeader string            `json:"credential_header,omitempty"`
	// Optional stdio env key names the recipe expects the operator to fill after add (labels only; values are never shipped).
	EnvKeys []McpRecipeEnvKey `json:"env_keys,omitempty"`
	Class   McpProviderClass  `json:"class"`
	// Already present in this catalog scope.
	Added bool `json:"added"`
	// True when a project overlay could declare this recipe (loopback HTTP, no credentials). Remote and stdio recipes are device-only.
	ProjectOK bool `json:"project_ok"`
}

// McpRecipeCatalogResponse
type McpRecipeCatalogResponse struct {
	Recipes []McpRecipe `json:"recipes"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v McpRecipeCatalogResponse) MarshalJSON() ([]byte, error) {
	type wire McpRecipeCatalogResponse
	value := wire(v)
	if value.Recipes == nil {
		value.Recipes = []McpRecipe{}
	}
	return literaljson.Marshal(value)
}

// McpRecipeEnvKey
type McpRecipeEnvKey struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}

// McpToolInfo
type McpToolInfo struct {
	// Host-qualified tool name (mcp_<provider>_<tool>).
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// McpToolListResponse
type McpToolListResponse struct {
	Tools []McpToolInfo `json:"tools"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v McpToolListResponse) MarshalJSON() ([]byte, error) {
	type wire McpToolListResponse
	value := wire(v)
	if value.Tools == nil {
		value.Tools = []McpToolInfo{}
	}
	return literaljson.Marshal(value)
}

// MessageContentPart
type MessageContentPart struct {
	Content   string           `json:"content"`
	Origin    MessageOrigin    `json:"origin"`
	Authority ContentAuthority `json:"authority"`
	TrustTier ContentTrustTier `json:"trust_tier"`
	// Optional host-stamped source identity such as a tool or attachment name.
	Source string `json:"source,omitempty"`
	// Optional MIME type for this text projection.
	MediaType string `json:"media_type,omitempty"`
	// Family the host detected for a payload attachment. Absent on other parts.
	AttachmentKind AttachmentKind `json:"attachment_kind,omitempty"`
	// Host-stamped visual derived from this attachment or path reference. Edit restoration keeps the original source part instead of relinking this derived image again.
	ArtifactID string `json:"artifact_id,omitempty"`
	// Stable blob ID for a payload attachment, used to restage Edit/rewind.
	BlobID string `json:"blob_id,omitempty"`
	// Host-stamped locator the agent can open. Payload attachments use a host-data-relative path (`prompt-attachments/{blob_id}/{name}`). path_file / path_folder retrieval parts use the canonical display path: bare relative to the session's active folder, qualified with `@label/` for any other attached folder. Absent when the part has no openable body (search_hit, user prose, host notices).
	Path string `json:"path,omitempty"`
	// Attached root a path_file / path_folder reference resolves under. Absent on payload attachments, search hits, prose, and host notices.
	RootID string `json:"root_id,omitempty"`
	// Full decoded body size for a payload attachment, before preview truncation. Absent for coordinate-only references.
	SizeBytes int64 `json:"size_bytes,omitempty"`
	// Set on retrieval parts only. Absent for user prose, host notices, and attachment payloads, whose kind comes from origin and media_type.
	ReferenceKind MessageReferenceKind `json:"reference_kind,omitempty"`
	// Indexed row's hit_kind for a search_hit reference — the same value the evidence index resolved, not the client's request.
	HitKind string `json:"hit_kind,omitempty"`
	// Indexed row's source_ref for a search_hit reference.
	SourceRef string `json:"source_ref,omitempty"`
	// Indexed row's canonical session coordinate for a search_hit reference.
	SourceSessionID string `json:"source_session_id,omitempty"`
	// Inclusive 1-based first line of a path_file reference's scope. Absent when the reference named a whole file.
	StartLine int `json:"start_line,omitempty"`
	// Inclusive 1-based last line of a path_file reference's scope.
	EndLine int `json:"end_line,omitempty"`
}

// MessageDiet Host diet strategy override stamped at commit.
type MessageDiet struct {
	// The strategy, such as preserve_structure.
	Stamp  string            `json:"stamp"`
	Source MessageDietSource `json:"source,omitempty"`
}

// MessageEvent One transcript row change. message is always the full post-write row: apply it as a whole-row snapshot ordered by seq, never a field merge onto a cached row — an absent field means the row no longer has it.
type MessageEvent struct {
	SessionID string          `json:"session_id"`
	Op        MessageChangeOp `json:"op"`
	Seq       int64           `json:"seq,omitempty"`
	Message   Message         `json:"message"`
}

// MessageNavigationResponse
type MessageNavigationResponse struct {
	ContentSHA256 string                `json:"content_sha256"`
	References    []NavigationReference `json:"references"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v MessageNavigationResponse) MarshalJSON() ([]byte, error) {
	type wire MessageNavigationResponse
	value := wire(v)
	if value.References == nil {
		value.References = []NavigationReference{}
	}
	return literaljson.Marshal(value)
}

// ModelPolicy An absent coordinator or lite assigns no model at this layer.
type ModelPolicy struct {
	Coordinator *ModelRefDTO `json:"coordinator,omitempty"`
	Lite        *ModelRefDTO `json:"lite,omitempty"`
	AgentPool   AgentPoolDTO `json:"agent_pool"`
	// Overrides keyed by provider and model; omitted pairs inherit.
	ThinkingOverrides []ThinkingOverride `json:"thinking_overrides,omitempty"`
}

// ModelPolicyEvent
type ModelPolicyEvent struct {
	Scope  string `json:"scope"`
	Action string `json:"action"`
}

// ModelPolicyPatch Omitted keys stay stored. A null coordinator or lite clears this layer's assignment so it inherits. A present thinking_overrides array replaces this layer's overrides; an empty array restores inheritance.
type ModelPolicyPatch struct {
	Coordinator       *ModelRefDTO        `json:"coordinator,omitempty"`
	Lite              *ModelRefDTO        `json:"lite,omitempty"`
	AgentPool         *AgentPoolDTO       `json:"agent_pool,omitempty"`
	ThinkingOverrides *[]ThinkingOverride `json:"thinking_overrides,omitempty"`
}

// ModelRoleEligibility
type ModelRoleEligibility struct {
	// Host assignment decision. Unknown tool support does not block an otherwise chat-capable model.
	Selectable bool   `json:"selectable"`
	State      string `json:"state"`
	Code       string `json:"code"`
	Reason     string `json:"reason"`
	RuleID     string `json:"rule_id,omitempty"`
}

// ModelRoleEligibilitySet
type ModelRoleEligibilitySet struct {
	Coordinator ModelRoleEligibility `json:"coordinator"`
	AgentPool   ModelRoleEligibility `json:"agent_pool"`
	Lite        ModelRoleEligibility `json:"lite"`
}

// ModelRuleWarning
type ModelRuleWarning struct {
	Table ModelRuleTable `json:"table"`
	// Zero-based rule position within this table.
	Index  int                    `json:"index"`
	Reason ModelRuleWarningReason `json:"reason"`
}

// ModelRuleWarningListResponse
type ModelRuleWarningListResponse struct {
	// Device rule locations needing repair. Selector values stay private.
	ModelRuleWarnings []ModelRuleWarning `json:"model_rule_warnings"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ModelRuleWarningListResponse) MarshalJSON() ([]byte, error) {
	type wire ModelRuleWarningListResponse
	value := wire(v)
	if value.ModelRuleWarnings == nil {
		value.ModelRuleWarnings = []ModelRuleWarning{}
	}
	return literaljson.Marshal(value)
}

// NavigationReference A producer destination and its bounded host resolution. Navigation never supplies citation grounding.
type NavigationReference struct {
	ID string `json:"id"`
	// Markdown occurrence kind (link, code, fence, or text).
	Syntax string `json:"syntax"`
	// Exact Markdown destination or standalone path token; independent of display label.
	Mention   string `json:"mention"`
	ProjectID string `json:"project_id"`
	RootID    string `json:"root_id,omitempty"`
	Path      string `json:"path"`
	// Host-recorded logical identity for a file outside the project folders.
	FileID string `json:"file_id,omitempty"`
	// Host-recorded visible chat location identifier that admitted an outside reference.
	LocationID        string                      `json:"location_id,omitempty"`
	EntryKind         NavigationEntryKind         `json:"entry_kind,omitempty"`
	Status            NavigationStatus            `json:"status"`
	UnavailableReason NavigationUnavailableReason `json:"unavailable_reason,omitempty"`
	// True only for an authored Markdown destination, rather than an inferred prose path.
	Explicit bool `json:"explicit"`
	// The current address is absent and has retained deletion history. Availability is rechecked when opening.
	Deleted    bool   `json:"deleted,omitempty"`
	RepoID     string `json:"repo_id,omitempty"`
	WorktreeID string `json:"worktree_id,omitempty"`
	Revision   string `json:"revision,omitempty"`
	WorkerID   string `json:"worker_id,omitempty"`
	// Worker workspace key when this target belongs to a worker's own copy of the project.
	WorkspaceKey string `json:"workspace_key,omitempty"`
	// Opaque incarnation token of the worker workspace at resolution time.
	Incarnation string `json:"incarnation,omitempty"`
	// Subject checkpoint identifier when a reviewer link resolves to a checkpoint.
	CheckpointID string             `json:"checkpoint_id,omitempty"`
	Line         int                `json:"line,omitempty"`
	EndLine      int                `json:"end_line,omitempty"`
	Candidates   []NavigationTarget `json:"candidates,omitempty"`
}

// NavigationTarget
type NavigationTarget struct {
	ProjectID string `json:"project_id"`
	RootID    string `json:"root_id"`
	Path      string `json:"path"`
	// Host-recorded logical identity for a file outside the project folders.
	FileID string `json:"file_id,omitempty"`
	// Host-recorded visible chat location identifier that admitted an outside target.
	LocationID string              `json:"location_id,omitempty"`
	EntryKind  NavigationEntryKind `json:"entry_kind"`
	WorkerID   string              `json:"worker_id,omitempty"`
	// Worker workspace key when this target belongs to a worker's own copy of the project.
	WorkspaceKey string `json:"workspace_key,omitempty"`
	// Opaque incarnation token of the worker workspace at resolution time.
	Incarnation string `json:"incarnation,omitempty"`
	// Subject checkpoint identifier when a reviewer link resolves to a checkpoint.
	CheckpointID string `json:"checkpoint_id,omitempty"`
	// Verified repository identifier when the target belongs to an attached Git repository.
	RepoID string `json:"repo_id,omitempty"`
	// Verified registered checkout identifier when the target belongs to a Git checkout.
	WorktreeID string `json:"worktree_id,omitempty"`
	// Captured revision or immutable Git object identifier for historical navigation.
	Revision string `json:"revision,omitempty"`
}

// NoticeCopy Rendered user-notice copy for the accompanying catalog code.
type NoticeCopy struct {
	Title           string         `json:"title"`
	Message         string         `json:"message"`
	SuggestedAction string         `json:"suggested_action,omitempty"`
	Actions         []NoticeAction `json:"actions,omitempty"`
}

// OAROnFireEvent One Open Agent Rules publish_event record. It is host-observed telemetry, never a fact visible to another rule at the occurrence.
type OAROnFireEvent struct {
	SessionID string `json:"session_id"`
	// Qualified OAR rule identifier.
	Rule   string `json:"rule"`
	Anchor string `json:"anchor"`
	Effect string `json:"effect"`
}

// ObserveEditorDocumentRequest
type ObserveEditorDocumentRequest struct {
	ClientID string `json:"client_id"`
}

// OpenChatLocationFileRequest
type OpenChatLocationFileRequest struct {
	// File row path under the location root.
	Path string `json:"path"`
}

// OpenEditorDocumentRequest Use file_id for an outside file, or root_id and path for an attached file.
type OpenEditorDocumentRequest struct {
	// Existing editor document UUID for reopening a retained checkout-bound draft across restarts.
	DocumentID string `json:"document_id,omitempty"`
	// Recorded project file identity for an outside tab.
	FileID string `json:"file_id,omitempty"`
	// Root-relative, slash-separated file path.
	Path string `json:"path,omitempty"`
	// Attached root that contains the file.
	RootID string `json:"root_id,omitempty"`
	// Worker workspace selector; always refused with 403 source_read_only.
	WorkspaceKey string `json:"workspace_key,omitempty"`
	// Stable id for the client view opening the document.
	ClientID string `json:"client_id"`
	// Explicit decoding for BOM-less UTF-16 text.
	DecodeAs string           `json:"decode_as,omitempty"`
	Replica  *RetainedReplica `json:"replica,omitempty"`
}

// OpenOutsideFileRequest
type OpenOutsideFileRequest struct {
	// The chat whose Files section receives the file.
	SessionID string `json:"session_id"`
	// Absolute host path the person chose in the native file picker.
	Path string `json:"path"`
}

// OpenedOutsideFile
type OpenedOutsideFile struct {
	// The project's outside namespace.
	RootID string `json:"root_id"`
	// The file's outside-namespace path.
	Path     string             `json:"path"`
	FileID   string             `json:"file_id"`
	Location SourceChatLocation `json:"location"`
}

// OverlappingStandingWatch
type OverlappingStandingWatch struct {
	WatchID          string `json:"watch_id"`
	Name             string `json:"name"`
	State            string `json:"state"`
	ConditionSummary string `json:"condition_summary"`
}

// OverlayMergePlan
type OverlayMergePlan struct {
	// Reason the pending results are unavailable. No counts or paths accompany it.
	Unreadable string `json:"unreadable,omitempty"`
	// Names of workers whose pending results could not be read. The counts and paths cover the others.
	UnreadableWorkers []string                 `json:"unreadable_workers,omitempty"`
	PendingCount      int                      `json:"pending_count,omitempty"`
	SharedPaths       []OverlayMergeSharedPath `json:"shared_paths,omitempty"`
	Entries           []OverlayMergePlanEntry  `json:"entries,omitempty"`
}

// OverlayMergePlanEntry One worker's latest pending result.
type OverlayMergePlanEntry struct {
	// Handle of the result.
	OverlayID string `json:"overlay_id"`
	// Name of the worker that delivered it.
	Worker       string   `json:"worker"`
	AgentType    string   `json:"agent_type,omitempty"`
	ChangedPaths []string `json:"changed_paths,omitempty"`
}

// OverlayMergeSharedPath
type OverlayMergeSharedPath struct {
	Path string `json:"path"`
	// Handles of the pending results that change this path.
	OverlayIDs []string `json:"overlay_ids"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v OverlayMergeSharedPath) MarshalJSON() ([]byte, error) {
	type wire OverlayMergeSharedPath
	value := wire(v)
	if value.OverlayIDs == nil {
		value.OverlayIDs = []string{}
	}
	return literaljson.Marshal(value)
}

// OverlayPromotion Project file snapshots recorded by the host at the merge event.
type OverlayPromotion struct {
	Files []FileEditSnapshot `json:"files"`
	// Further promoted text changes that files does not hold because the result reached its bound. Source history holds them.
	FilesOmitted int `json:"files_omitted,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v OverlayPromotion) MarshalJSON() ([]byte, error) {
	type wire OverlayPromotion
	value := wire(v)
	if value.Files == nil {
		value.Files = []FileEditSnapshot{}
	}
	return literaljson.Marshal(value)
}

// PendingFeedback Live coordinator→human ask awaiting a response.
type PendingFeedback struct {
	// Route key and stable identity for the pending input.
	PhaseID string `json:"phase_id"`
	// Card question (one decision; markdown OK; host-capped at 800 code points so the prompt fits the 12rem composer-dock prompt area).
	Prompt       string               `json:"prompt"`
	ResponseType FeedbackResponseType `json:"response_type,omitempty"`
	// Choice options for single_choice/multi_choice asks.
	Options []string `json:"options,omitempty"`
	// Whether a free-text answer outside options is accepted (choice asks).
	AllowOther bool `json:"allow_other,omitempty"`
	// Exact visual artifact under review.
	ArtifactID string `json:"artifact_id,omitempty"`
	// Exact visual artifacts under comparison.
	ArtifactIDs []string `json:"artifact_ids,omitempty"`
	Purpose     string   `json:"purpose,omitempty"`
	// Run revision that issued this request; retained with the answer for audit.
	IssuedRevision int64            `json:"issued_revision,omitempty"`
	Secret         *SecretInputMeta `json:"secret,omitempty"`
}

// PendingWorkflowStart
type PendingWorkflowStart struct {
	WorkflowID      string `json:"workflow_id"`
	WorkflowVersion string `json:"workflow_version"`
	PresetID        string `json:"preset_id,omitempty"`
	Label           string `json:"label,omitempty"`
}

// PersistWorkflowRequest
type PersistWorkflowRequest struct {
	Version string `json:"version"`
	Confirm bool   `json:"confirm"`
	Trigger string `json:"trigger,omitempty"`
}

// PersistWorkflowResponse
type PersistWorkflowResponse struct {
	Path    string          `json:"path"`
	Summary WorkflowSummary `json:"summary"`
}

// Person A human who acts on this host. Durable authorship names a person by id; the window or tab they used is a separate client id.
type Person struct {
	ID   string     `json:"id"`
	Role PersonRole `json:"role"`
}

// PinEditorDocumentRequest
type PinEditorDocumentRequest struct {
	ClientID string `json:"client_id"`
	// Reserves this snapshot for the save with this operation identity. Omit for a bounded read snapshot.
	OperationID string `json:"operation_id,omitempty"`
}

// PowerSettingsResponse
type PowerSettingsResponse struct {
	// Device preference for preventing macOS idle sleep while authoritative host work is active.
	KeepAwakeWhileWorking bool `json:"keep_awake_while_working"`
	// Whether this host supports an idle-sleep assertion.
	Supported bool `json:"supported"`
	// Whether the host currently holds the assertion.
	Inhibiting bool `json:"inhibiting"`
	// Number of distinct active host work leases keeping the assertion requested.
	ActiveWorkCount int `json:"active_work_count"`
	// Most recent assertion failure, omitted after a successful acquisition.
	LastError string `json:"last_error,omitempty"`
	// Live background commands currently running across all projects that quitting Painted Wolf Code will terminate.
	BackgroundProcesses []ProjectBackgroundProcess `json:"background_processes,omitempty"`
}

// PreflightEvent Host readiness changed while the app was running. Device-scoped: the report is about the machine, not one project, even when a probe's result names the projects it is about.
// Carries no verdict. A probe's copy, tier, and scope resolve together from the user-notice catalog when `GET /v1/preflight` runs, so re-reading is what keeps one condition described one way.
type PreflightEvent struct {
	// Probe whose verdict may have moved, e.g. `provider_configured`. A hint for clients that only care about some of them; the report is still the authority on every probe.
	ProbeID string `json:"probe_id"`
}

// PreflightProbe
type PreflightProbe struct {
	// Stable probe id, e.g. `git_engine`.
	ID     string `json:"id"`
	Status string `json:"status"`
	// User-notice code for a non-ok result, e.g. `GIT_ENGINE_UNAVAILABLE`. Absent when status is `ok`.
	Code string `json:"code,omitempty"`
	// Structured facts for the copy template (e.g. `want`/`got`). Never a path under the user's home directory and never a secret.
	Detail map[string]string `json:"detail,omitempty"`
	// Whether this result leaves the app usable. Host-declared in the user-notice catalog; clients must not derive it from `status`.
	Tier NoticeTier `json:"tier,omitempty"`
	// Where this result renders. Host-declared; clients must not infer placement from the surface the notice arrived on.
	Scope NoticeScope `json:"scope,omitempty"`
	// Which declared resolution produced `tier`/`scope`. One code can mean two different conditions — `OS_BELOW_FLOOR` blocks the app when the OS is genuinely too old but is only a missing capability when the version could not be read — so the resolution, not the code, is the unit of partitioning. `default` for unconditional notices.
	Resolution         string              `json:"resolution,omitempty"`
	CatastrophicDetail *CatastrophicDetail `json:"catastrophic_detail,omitempty"`
	// Rendered catalog title. Den displays wire copy only.
	Title string `json:"title,omitempty"`
	// Rendered catalog message.
	Message string `json:"message,omitempty"`
	// Rendered catalog remedy. Preflight reports and never remediates — the app does not run this on the user's behalf.
	SuggestedAction string `json:"suggested_action,omitempty"`
	// Structured in-app destinations for the remedy; clients never infer them from copy.
	Actions []NoticeAction `json:"actions,omitempty"`
}

// PreflightReport
type PreflightReport struct {
	// Worst status across all probes. `degraded` means a capability is unavailable while the app still works; `blocked` means it cannot function.
	Overall string `json:"overall"`
	// Probe results in registration order.
	Probes                 []PreflightProbe       `json:"probes"`
	AttachmentCapabilities AttachmentCapabilities `json:"attachment_capabilities"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v PreflightReport) MarshalJSON() ([]byte, error) {
	type wire PreflightReport
	value := wire(v)
	if value.Probes == nil {
		value.Probes = []PreflightProbe{}
	}
	return literaljson.Marshal(value)
}

// PresenceChallenge One short-lived request for native user-presence verification. The proof payload is opaque canonical bytes naming its purpose and subject; the native shell signs it only after the operating system verifies the device user. The API bearer can begin a challenge but cannot complete one.
type PresenceChallenge struct {
	ChallengeID string `json:"challenge_id"`
	// Base64url without padding of the exact bytes the native shell signs.
	ProofPayload string `json:"proof_payload"`
	// Host-authored reason shown by the operating-system prompt.
	Prompt    string `json:"prompt"`
	ExpiresAt string `json:"expires_at"`
}

// PresenceProof Challenge-bound native user-presence proof. The signature covers the challenge payload plus the authenticator identifier.
type PresenceProof struct {
	ChallengeID   string                `json:"challenge_id"`
	Authenticator PresenceAuthenticator `json:"authenticator"`
	// Base64url without padding Ed25519 signature from the installed desktop shell.
	Signature string `json:"signature"`
}

// PreviewActionOverlay
type PreviewActionOverlay struct {
	Label  string   `json:"label"`
	Target string   `json:"target,omitempty"`
	X      *float64 `json:"x,omitempty"`
	Y      *float64 `json:"y,omitempty"`
	W      *float64 `json:"w,omitempty"`
	H      *float64 `json:"h,omitempty"`
}

// PreviewAttachment Held page identity for restoring a preview watch; frames are omitted
type PreviewAttachment struct {
	SessionID string `json:"session_id"`
	PageID    string `json:"page_id"`
	// Assistant transcript row that originated this preview surface.
	AssistantMessageID string `json:"assistant_message_id"`
	// Tool invocation within the containing assistant row.
	ToolCallID      string `json:"tool_call_id"`
	ParentSessionID string `json:"parent_session_id,omitempty"`
	Width           int    `json:"width,omitempty"`
	Height          int    `json:"height,omitempty"`
	URL             string `json:"url,omitempty"`
	Title           string `json:"title,omitempty"`
	Idle            *bool  `json:"idle,omitempty"`
}

// PreviewEvent Read-only live page mirror (CDP screencast frames + driven-action overlay). Frames ride the authenticated host SSE channel; Den never forwards input.
type PreviewEvent struct {
	Op        PreviewEventOp `json:"op"`
	SessionID string         `json:"session_id"`
	PageID    string         `json:"page_id"`
	// Assistant transcript row that originated this preview surface.
	AssistantMessageID string `json:"assistant_message_id"`
	// Tool invocation within the containing assistant row.
	ToolCallID      string                `json:"tool_call_id"`
	ParentSessionID string                `json:"parent_session_id,omitempty"`
	Seq             int64                 `json:"seq"`
	Mime            string                `json:"mime,omitempty"`
	JpegB64         string                `json:"jpeg_b64,omitempty"`
	Width           int                   `json:"width,omitempty"`
	Height          int                   `json:"height,omitempty"`
	URL             string                `json:"url,omitempty"`
	Title           string                `json:"title,omitempty"`
	Idle            *bool                 `json:"idle,omitempty"`
	Action          *PreviewActionOverlay `json:"action,omitempty"`
}

// PreviewListResponse
type PreviewListResponse struct {
	Previews []PreviewAttachment `json:"previews"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v PreviewListResponse) MarshalJSON() ([]byte, error) {
	type wire PreviewListResponse
	value := wire(v)
	if value.Previews == nil {
		value.Previews = []PreviewAttachment{}
	}
	return literaljson.Marshal(value)
}

// PreviewWatchRequest
type PreviewWatchRequest struct {
	Watching bool   `json:"watching"`
	PageID   string `json:"page_id"`
}

// PreviewWatchResult
type PreviewWatchResult struct {
	Watching bool   `json:"watching"`
	PageID   string `json:"page_id"`
}

// PricingSourceMeta
type PricingSourceMeta struct {
	ID         string              `json:"id"`
	Label      string              `json:"label"`
	Kind       string              `json:"kind"`
	Enabled    bool                `json:"enabled"`
	Status     PricingSourceStatus `json:"status"`
	UpdatedAt  *time.Time          `json:"updated_at,omitempty"`
	FetchedAt  *time.Time          `json:"fetched_at,omitempty"`
	ModelCount int                 `json:"model_count,omitempty"`
	// A background fetch of this source is in flight; status and freshness still describe the last settled attempt.
	Refreshing bool `json:"refreshing,omitempty"`
}

// ProgressChange
type ProgressChange struct {
	Verification *ProgressVerification `json:"verification,omitempty"`
	Kind         ProgressChangeKind    `json:"kind"`
	Label        string                `json:"label"`
	// The step's prior label when it was re-scoped (updated rows only).
	PrevLabel string `json:"prev_label,omitempty"`
	State     string `json:"state"`
}

// ProgressCompleteMeta
type ProgressCompleteMeta struct {
	Steps []ProgressStep `json:"steps"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProgressCompleteMeta) MarshalJSON() ([]byte, error) {
	type wire ProgressCompleteMeta
	value := wire(v)
	if value.Steps == nil {
		value.Steps = []ProgressStep{}
	}
	return literaljson.Marshal(value)
}

// ProgressDigest
type ProgressDigest struct {
	Steps    []ProgressStep `json:"steps"`
	Revision uint64         `json:"revision"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProgressDigest) MarshalJSON() ([]byte, error) {
	type wire ProgressDigest
	value := wire(v)
	if value.Steps == nil {
		value.Steps = []ProgressStep{}
	}
	return literaljson.Marshal(value)
}

// ProgressEvent
type ProgressEvent struct {
	Revision uint64 `json:"revision"`
}

// ProgressStep
type ProgressStep struct {
	Verification *ProgressVerification `json:"verification,omitempty"`
	State        string                `json:"state"`
	Label        string                `json:"label"`
}

// ProgressUpdateMeta Incremental progress update. `summary` states the plan it leaves; `steps` or `changes` list its rows unless they are too many to show.
type ProgressUpdateMeta struct {
	Changes []ProgressChange       `json:"changes,omitempty"`
	Steps   []ProgressStep         `json:"steps,omitempty"`
	Summary *ProgressUpdateSummary `json:"summary,omitempty"`
	Initial bool                   `json:"initial"`
}

// ProgressUpdateSummary The plan's state after a progress update; the full checklist remains in ProgressDigest.
type ProgressUpdateSummary struct {
	ChangeCount int `json:"change_count"`
	TotalSteps  int `json:"total_steps"`
	Pending     int `json:"pending"`
	Done        int `json:"done"`
	NA          int `json:"na"`
}

// ProgressVerification
type ProgressVerification struct {
	Status    VerificationDecision `json:"status"`
	Reason    string               `json:"reason,omitempty"`
	ReceiptID string               `json:"receipt_id,omitempty"`
	Subject   string               `json:"subject,omitempty"`
	Version   string               `json:"version,omitempty"`
	Assertion string               `json:"assertion,omitempty"`
}

// Project
type Project struct {
	ID    string        `json:"id"`
	Name  *string       `json:"name"`
	Roots []ProjectRoot `json:"roots"`
	// The project's namespace for files beyond every root. Source history addresses those files by this root id and their host path without its leading slash.
	OutsideRootID   string `json:"outside_root_id"`
	RootsGeneration int    `json:"roots_generation"`
	// Number of retained root chats, including archived chats and excluding worker sessions.
	SessionCount int  `json:"session_count"`
	Starred      bool `json:"starred"`
	// Computed from the project having exactly one primary draft root.
	IsDraft bool `json:"is_draft"`
	// Durable save-to-folder progress, or null when no transition is active.
	Promotion *ProjectPromotion `json:"promotion"`
	// A folder that can hold files of the person after a save to a folder: the old draft folder once the project is saved, absent when it is known to be gone or empty; or the prepared copy of a save that stopped while the chosen folder was set aside.
	LeftoverDraftPath string `json:"leftover_draft_path,omitempty"`
	// Product-render VisualArtifact id for the home-page project card (capture or render).
	CoverArtifactID *string `json:"cover_artifact_id,omitempty"`
	// Root session id for fetching cover bytes via GET /v1/sessions/{id}/artifacts/{artifact_id}.
	CoverRootSessionID *string `json:"cover_root_session_id,omitempty"`
	// Producer face of the designated cover artifact.
	CoverSource *string `json:"cover_source,omitempty"`
	// When the product-render cover was last designated.
	CoverUpdatedAt *time.Time `json:"cover_updated_at,omitempty"`
	// Newest activity_at among the project's sessions; null when it has none.
	LastActivityAt *time.Time `json:"last_activity_at,omitempty"`
	// When the person last opened the project: created a chat in it, or had one of its chats on screen (markSessionSeen). Fetching a session does not open its project.
	LastOpenedAt time.Time `json:"last_opened_at"`
	CreatedAt    time.Time `json:"created_at"`
	// Why the stored project cannot be opened. Only the project list returns such a project, so that it does not hide the others.
	Fault string `json:"fault,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v Project) MarshalJSON() ([]byte, error) {
	type wire Project
	value := wire(v)
	if value.Roots == nil {
		value.Roots = []ProjectRoot{}
	}
	return literaljson.Marshal(value)
}

// ProjectAgentContext Actual repository guidance available at one root-relative path. Built by the same AGENTS.md and project-skill resolvers used for model context.
type ProjectAgentContext struct {
	ProjectID           string                    `json:"project_id"`
	RootID              string                    `json:"root_id"`
	Path                string                    `json:"path"`
	InstructionsEnabled bool                      `json:"instructions_enabled"`
	SkillsEnabled       bool                      `json:"skills_enabled"`
	Instructions        []AgentContextInstruction `json:"instructions"`
	Skills              []AgentContextSkill       `json:"skills"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProjectAgentContext) MarshalJSON() ([]byte, error) {
	type wire ProjectAgentContext
	value := wire(v)
	if value.Instructions == nil {
		value.Instructions = []AgentContextInstruction{}
	}
	if value.Skills == nil {
		value.Skills = []AgentContextSkill{}
	}
	return literaljson.Marshal(value)
}

// ProjectBackgroundEvent Project-scoped background command lifecycle or listening port change.
type ProjectBackgroundEvent struct {
	ProjectID         string                             `json:"project_id"`
	ProcessID         string                             `json:"process_id"`
	SessionID         string                             `json:"session_id"`
	Action            string                             `json:"action"`
	Revision          int64                              `json:"revision"`
	Running           bool                               `json:"running"`
	Liveness          JobLiveness                        `json:"liveness,omitempty"`
	Ports             []string                           `json:"ports,omitempty"`
	ExitCode          *int                               `json:"exit_code,omitempty"`
	TerminationReason BackgroundProcessTerminationReason `json:"termination_reason,omitempty"`
	Process           *ProjectBackgroundProcess          `json:"process,omitempty"`
}

// ProjectBackgroundProcess One running or recently ended background command in a project, with live session metadata and attributed listening endpoints.
type ProjectBackgroundProcess struct {
	ProcessID string `json:"process_id"`
	ProjectID string `json:"project_id,omitempty"`
	// Display name of the owning project when listing across projects.
	ProjectName     string `json:"project_name,omitempty"`
	SessionID       string `json:"session_id"`
	SessionTitle    string `json:"session_title,omitempty"`
	SessionArchived bool   `json:"session_archived"`
	Command         string `json:"command"`
	RootID          string `json:"root_id,omitempty"`
	// Working directory relative to the matched project root.
	WorkingDir        string                             `json:"working_dir"`
	Ports             []string                           `json:"ports"`
	StartedAt         time.Time                          `json:"started_at"`
	EndedAt           *time.Time                         `json:"ended_at,omitempty"`
	Running           bool                               `json:"running"`
	Liveness          JobLiveness                        `json:"liveness,omitempty"`
	ExitCode          *int                               `json:"exit_code,omitempty"`
	TerminationReason BackgroundProcessTerminationReason `json:"termination_reason,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProjectBackgroundProcess) MarshalJSON() ([]byte, error) {
	type wire ProjectBackgroundProcess
	value := wire(v)
	if value.Ports == nil {
		value.Ports = []string{}
	}
	return literaljson.Marshal(value)
}

// ProjectBackgroundProcessListResponse
type ProjectBackgroundProcessListResponse struct {
	Processes []ProjectBackgroundProcess `json:"processes"`
	// Monotonic per-project background command revision.
	Revision int64 `json:"revision"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProjectBackgroundProcessListResponse) MarshalJSON() ([]byte, error) {
	type wire ProjectBackgroundProcessListResponse
	value := wire(v)
	if value.Processes == nil {
		value.Processes = []ProjectBackgroundProcess{}
	}
	return literaljson.Marshal(value)
}

// ProjectCostReport
type ProjectCostReport struct {
	Total                int         `json:"total"`
	SessionCount         int         `json:"session_count"`
	ArchivedSessionCount int         `json:"archived_session_count"`
	WorkerTaskCount      int         `json:"worker_task_count"`
	MaxSessionNanoUsd    int64       `json:"max_session_nano_usd"`
	MaxSessionTokens     int         `json:"max_session_tokens"`
	NextCursor           string      `json:"next_cursor,omitempty"`
	Summary              CostSummary `json:"summary"`
	// LLM utility usage attributed to the project but not to a session.
	ProjectUtilities CostSummary `json:"project_utilities"`
	// Usage retained after its session was deleted or expired.
	RetiredSessions CostSummary `json:"retired_sessions"`
	// One ordered page of top-level project sessions, including archived sessions. Totals and maxima cover the full project; total is the number matching the search.
	Sessions []ProjectCostSession `json:"sessions"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProjectCostReport) MarshalJSON() ([]byte, error) {
	type wire ProjectCostReport
	value := wire(v)
	if value.Sessions == nil {
		value.Sessions = []ProjectCostSession{}
	}
	return literaljson.Marshal(value)
}

// ProjectCostSession
type ProjectCostSession struct {
	Session SessionSummary `json:"session"`
	Cost    CostSummary    `json:"cost"`
}

// ProjectEvent
type ProjectEvent struct {
	ID      string             `json:"id"`
	Action  ProjectEventAction `json:"action"`
	Project *Project           `json:"project,omitempty"`
}

// ProjectListResponse
type ProjectListResponse struct {
	Projects []Project `json:"projects"`
	// Opaque cursor for the next project page; empty or omitted at the end.
	NextCursor string `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProjectListResponse) MarshalJSON() ([]byte, error) {
	type wire ProjectListResponse
	value := wire(v)
	if value.Projects == nil {
		value.Projects = []Project{}
	}
	return literaljson.Marshal(value)
}

// ProjectPromotion
type ProjectPromotion struct {
	// Identifier of this save attempt; send back when retrying a stopped save.
	PromotionID     string `json:"promotion_id"`
	DestinationPath string `json:"destination_path"`
	InitGit         bool   `json:"init_git"`
	Phase           string `json:"phase"`
	// Typed reason why the promotion stopped and kept its phase.
	RecoveryCode string `json:"recovery_code,omitempty"`
	// What the save waits for while the project is in use.
	WaitingFor string    `json:"waiting_for,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// ProjectRemovalAssessment
type ProjectRemovalAssessment struct {
	ProjectID         string                    `json:"project_id"`
	AssessmentToken   string                    `json:"assessment_token"`
	ExtensionRevision string                    `json:"extension_revision"`
	Complete          bool                      `json:"complete"`
	Checks            []ProjectRemovalCheck     `json:"checks"`
	Extensions        []ProjectRemovalExtension `json:"extensions"`
	// Active background commands running in this project that removing the project will terminate.
	BackgroundProcesses []ProjectBackgroundProcess `json:"background_processes,omitempty"`
	// Whether the running background commands could be read. When unknown, background_processes is absent and commands may still be running.
	BackgroundProcessesState ProjectRemovalCheckState `json:"background_processes_state,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProjectRemovalAssessment) MarshalJSON() ([]byte, error) {
	type wire ProjectRemovalAssessment
	value := wire(v)
	if value.Checks == nil {
		value.Checks = []ProjectRemovalCheck{}
	}
	if value.Extensions == nil {
		value.Extensions = []ProjectRemovalExtension{}
	}
	return literaljson.Marshal(value)
}

// ProjectRemovalCheck
type ProjectRemovalCheck struct {
	ProjectID string                   `json:"project_id"`
	Name      string                   `json:"name"`
	State     ProjectRemovalCheckState `json:"state"`
	Revision  string                   `json:"revision"`
	// Why an unknown check could not read the project's references. Absent when checked.
	Reason string `json:"reason,omitempty"`
}

// ProjectRemovalExtension
type ProjectRemovalExtension struct {
	PackID      string                 `json:"pack_id"`
	Disposition string                 `json:"disposition"`
	Reasons     []ProjectRemovalReason `json:"reasons"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProjectRemovalExtension) MarshalJSON() ([]byte, error) {
	type wire ProjectRemovalExtension
	value := wire(v)
	if value.Reasons == nil {
		value.Reasons = []ProjectRemovalReason{}
	}
	return literaljson.Marshal(value)
}

// ProjectRemovalProgress Live host-owned progress; absent once the recorded operation settles.
type ProjectRemovalProgress struct {
	Phase     string `json:"phase"`
	Completed int    `json:"completed"`
	Total     int    `json:"total"`
}

// ProjectRemovalReason
type ProjectRemovalReason struct {
	Code      string `json:"code"`
	SubjectID string `json:"subject_id"`
}

// ProjectRemovalRequest
type ProjectRemovalRequest struct {
	OperationID string `json:"operation_id"`
	// Folder to remove from the project. Without this field, the whole project is deleted; an empty or null one is refused. A folder removal takes no extensions.
	RootID           string   `json:"root_id,omitempty"`
	AssessmentToken  string   `json:"assessment_token"`
	RemoveExtensions []string `json:"remove_extensions"`
	// Ends the work that still uses the folder or project, then removes it. Otherwise that work keeps it, with the failure code root_busy. A forced removal also keeps it when some of the work does not end.
	Force bool `json:"force"`
	// Canonical digest of the dependents that an earlier root_busy result named to the caller. Required when force is true and dependents are present. The host ends no work when the live dependents differ.
	DependentsDigest string `json:"dependents_digest,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProjectRemovalRequest) MarshalJSON() ([]byte, error) {
	type wire ProjectRemovalRequest
	value := wire(v)
	if value.RemoveExtensions == nil {
		value.RemoveExtensions = []string{}
	}
	return literaljson.Marshal(value)
}

// ProjectRemovalResult
type ProjectRemovalResult struct {
	Progress    *ProjectRemovalProgress   `json:"progress,omitempty"`
	Assessment  *ProjectRemovalAssessment `json:"assessment,omitempty"`
	OperationID string                    `json:"operation_id"`
	ProjectID   string                    `json:"project_id"`
	// Folder that this operation removes. Absent when it deletes the project.
	RootID       string `json:"root_id,omitempty"`
	ProjectState string `json:"project_state"`
	// Whether the project still has the folder. Present with root_id.
	RootState         string            `json:"root_state,omitempty"`
	CleanupState      string            `json:"cleanup_state"`
	ManagedFilesState ManagedFilesState `json:"managed_files_state,omitempty"`
	Extensions        []string          `json:"extensions"`
	Reason            string            `json:"reason"`
	FailureCode       string            `json:"failure_code"`
	Documents         int               `json:"documents"`
	Sessions          int               `json:"sessions"`
	Workers           int               `json:"workers"`
	// Changes of workers that were neither merged nor rejected, however the worker ended.
	Overlays int `json:"overlays"`
	// How many of the overlays come from a worker that failed.
	FailedOverlays int `json:"failed_overlays,omitempty"`
	// How many of the overlays come from a worker that was stopped.
	CanceledOverlays int `json:"canceled_overlays,omitempty"`
	// Files that an interrupted merge left changed and that cannot be restored, named by their folder. The removal leaves them as they are.
	MergedFiles []string `json:"merged_files,omitempty"`
	// Paths or identifiers of open or unsaved documents that blocked an unforced removal.
	DocumentPaths []string `json:"document_paths,omitempty"`
	// Titles or identifiers of active or preparing chats that blocked an unforced removal.
	SessionTitles []string `json:"session_titles,omitempty"`
	// Workers with an ended job that cannot be read in full, so that its changes can only be given up. The jobs are counted in overlays.
	UnreadableWorkers []string `json:"unreadable_workers,omitempty"`
	// Running background commands that kept the folder or project.
	BackgroundProcesses []ProjectBackgroundProcess `json:"background_processes,omitempty"`
	// Canonical digest of the dependents when failure_code is root_busy.
	DependentsDigest string `json:"dependents_digest,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProjectRemovalResult) MarshalJSON() ([]byte, error) {
	type wire ProjectRemovalResult
	value := wire(v)
	if value.Extensions == nil {
		value.Extensions = []string{}
	}
	return literaljson.Marshal(value)
}

// ProjectRoot
type ProjectRoot struct {
	ID   string `json:"id"`
	Path string `json:"path"`
	// Canonical display label and case-insensitive @label addressing token. Draft roots use the temporary label Draft; attached roots default to the folder basename.
	Label string `json:"label"`
	// A known root-wide credential screening failure and a local remediation. Model admission independently requires current coverage.
	CredentialScreeningIssue string    `json:"credential_screening_issue,omitempty"`
	IsPrimary                bool      `json:"is_primary"`
	GitRemoteHash            *string   `json:"git_remote_hash,omitempty"`
	AddedAt                  time.Time `json:"added_at"`
	// Engine-created draft workspace or user-attached folder.
	Kind string `json:"kind"`
}

// ProjectSettingsRejectedRow
type ProjectSettingsRejectedRow struct {
	Code ProjectSettingsRejectCode `json:"code"`
	// What was wrong, naming the file.
	Detail string `json:"detail"`
}

// ProjectSourceEntryCreatedResponse Completed in-app creation. File creations also return the committed
// sha256 and byte length so callers can guard subsequent mutations without
// a separate read.
type ProjectSourceEntryCreatedResponse struct {
	// Normalized repo-relative path (slash-separated)
	Path string `json:"path"`
	// Lowercase hex SHA-256 of the created file bytes (omitted for folders)
	SHA256 string `json:"sha256,omitempty"`
	// Size in bytes of the created file (omitted for folders)
	SizeBytes *int64 `json:"size_bytes,omitempty"`
}

// ProjectSourceLifecycleResponse Canonical address a rename or copy landed on.
type ProjectSourceLifecycleResponse struct {
	// Attached root that contains the new path
	RootID string `json:"root_id"`
	// Normalized root-relative path (slash-separated)
	Path string `json:"path"`
}

// ProjectSourceReadResponse Sandbox-validated project file content or metadata for the in-app
// source viewer. Editable ceiling is 4 MiB. When over_limit or binary is
// true, content is empty and Den opens an info card or image tab (bytes
// via GET …/source/raw). Truncated-prefix reads are not returned.
// UTF-16LE and UTF-16BE text is decoded for editing; other non-UTF-8 text
// is refused with 415 unsupported_encoding rather than reported as binary.
type ProjectSourceReadResponse struct {
	// Stable identity of the logical file across moves and workspaces; absent until the source ledger has recorded this path.
	FileID string `json:"file_id,omitempty"`
	// The recorded version holding exactly the content read; absent when the ledger has not yet recorded this content (an external change the watcher has not settled). A read records nothing.
	VersionID string `json:"version_id,omitempty"`
	// Physical project or worker workspace that served this read.
	WorkspaceID   string              `json:"workspace_id"`
	WorkspaceKind SourceWorkspaceKind `json:"workspace_kind"`
	// Worker workspace key when this read was served from a worker's own copy of the project.
	WorkspaceKey string `json:"workspace_key,omitempty"`
	// Opaque incarnation token of the worker workspace at read time.
	Incarnation string `json:"incarnation,omitempty"`
	// Normalized repo-relative path (slash-separated)
	Path string `json:"path"`
	// Supported host grammar for this path, matching the editor_language contribution fact. Omitted when no supported grammar applies.
	Language string `json:"language,omitempty"`
	// Full UTF-8 editor text when editable (byte-order marks stripped);
	// empty for over-limit or binary, and empty when an open response
	// carries the editor document, whose crdt_update holds the text
	Content string `json:"content"`
	// True when size_bytes exceeds the 4 MiB editable ceiling
	OverLimit bool `json:"over_limit"`
	// True for non-text content (including images). Content is empty;
	// image tabs load bytes from GET …/source/raw.
	Binary bool `json:"binary"`
	// Original file size on disk in bytes
	SizeBytes int64 `json:"size_bytes"`
	// File modification time (UTC)
	ModifiedAt string `json:"modified_at,omitempty"`
	// Sniffed content type (not extension-derived)
	MIME string `json:"mime,omitempty"`
	// Hex SHA-256 of on-disk bytes (BOM included when present), set only
	// for full editable text reads. Echo it as base_sha256 on an editor save.
	SHA256 string `json:"sha256,omitempty"`
	// Attached root that served the read (the mirrored root for worker
	// overlay reads); path is root-relative to it. Echo it as root_id
	// to pin later reads and saves to the same root.
	RootID string `json:"root_id,omitempty"`
	// Round-trip encoding for editable text (and over-limit text metadata).
	// Omitted for binary and image reads. Echo on PUT /source.
	Encoding SourceEncoding `json:"encoding,omitempty"`
	// Present only for an absent path opened with include_deleted. Current content and SHA-256 remain empty and writable is false.
	Deleted *SourceDeletedFile `json:"deleted,omitempty"`
	// True when owner-write mode bits are set at load. Report only — the
	// write path still fails honestly if the fact was stale.
	Writable bool `json:"writable"`
}

// ProjectSourceWriteResponse Completed in-app editor save.
type ProjectSourceWriteResponse struct {
	// Normalized repo-relative path (slash-separated)
	Path string `json:"path"`
	// New file size in bytes
	SizeBytes int64 `json:"size_bytes"`
	// Hex SHA-256 of the saved content (base for the next save)
	SHA256 string `json:"sha256"`
}

// ProjectTrust What a project supplies, which of it applies, and what has moved since it was read. One read shared by the composer chip and Project configuration so those surfaces cannot disagree.
type ProjectTrust struct {
	Review ProjectTrustReview `json:"review"`
	// Distinct files whose current contents have not been marked read.
	UnreadCount int                   `json:"unread_count"`
	ProjectID   string                `json:"project_id"`
	Surfaces    []ProjectTrustSurface `json:"surfaces"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProjectTrust) MarshalJSON() ([]byte, error) {
	type wire ProjectTrust
	value := wire(v)
	if value.Surfaces == nil {
		value.Surfaces = []ProjectTrustSurface{}
	}
	return literaljson.Marshal(value)
}

// ProjectTrustReview The shared Trust comparison. Marking it read preserves its identity and files.
type ProjectTrustReview struct {
	ID        string            `json:"id"`
	ProjectID string            `json:"project_id"`
	Changes   []TrustFileChange `json:"changes"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProjectTrustReview) MarshalJSON() ([]byte, error) {
	type wire ProjectTrustReview
	value := wire(v)
	if value.Changes == nil {
		value.Changes = []TrustFileChange{}
	}
	return literaljson.Marshal(value)
}

// ProjectTrustSurface One discovered surface joined to what the human enabled and last read.
type ProjectTrustSurface struct {
	ID    TrustSurfaceId    `json:"id"`
	Label string            `json:"label"`
	Group TrustSurfaceGroup `json:"group"`
	// Number of discovered items. For skills this is what the loader will use, so a name shadowed across roots is counted once.
	Count          int                `json:"count"`
	Items          []TrustSurfaceItem `json:"items"`
	DeviceEnabled  bool               `json:"device_enabled"`
	ProjectEnabled bool               `json:"project_enabled"`
	// Whether the surface currently affects the project.
	Applying bool `json:"applying"`
	// Whether the tree matches the version last read. An unseen surface still applies; reading does not change what the agent gets.
	Seen bool `json:"seen"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProjectTrustSurface) MarshalJSON() ([]byte, error) {
	type wire ProjectTrustSurface
	value := wire(v)
	if value.Items == nil {
		value.Items = []TrustSurfaceItem{}
	}
	return literaljson.Marshal(value)
}

// ProjectWatch
type ProjectWatch struct {
	WatchID       string         `json:"watch_id"`
	OwnerKind     string         `json:"owner_kind"`
	ProjectID     string         `json:"project_id"`
	SessionID     string         `json:"session_id,omitempty"`
	Handle        string         `json:"handle,omitempty"`
	Revision      int            `json:"revision"`
	AgentWatch    *AgentWatch    `json:"agent_watch,omitempty"`
	StandingWatch *StandingWatch `json:"standing_watch,omitempty"`
}

// ProjectWatchSnapshot Watches and recent runs share an event position for reconciliation.
// The owner filter selects watches. Agent-only snapshots return an
// empty runs array. Spend estimates include all enabled standing watches in the project.
type ProjectWatchSnapshot struct {
	// Monotone project watch event position, independent of the editable watch revision.
	Sequence int64 `json:"sequence"`
	// Outstanding standing runs and all runs ended in the last 24 hours, including completed or deleted watches.
	Runs                     []WatchRun     `json:"runs"`
	Watches                  []ProjectWatch `json:"watches"`
	DailySpendCapNanoUsd     int64          `json:"daily_spend_cap_nano_usd"`
	HasUnpricedStandingWatch bool           `json:"has_unpriced_standing_watch"`
	EnabledStandingTotal     int            `json:"enabled_standing_total"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProjectWatchSnapshot) MarshalJSON() ([]byte, error) {
	type wire ProjectWatchSnapshot
	value := wire(v)
	if value.Runs == nil {
		value.Runs = []WatchRun{}
	}
	if value.Watches == nil {
		value.Watches = []ProjectWatch{}
	}
	return literaljson.Marshal(value)
}

// PromoteProjectRequest
type PromoteProjectRequest struct {
	// An empty folder that receives the draft through a restart-safe save.
	RootPath string `json:"root_path"`
	// Initialise a git repository in the staged workspace before installation.
	InitGit bool `json:"init_git,omitempty"`
	// Identifier of an existing save when retrying; fails with promotion_conflict if that save is no longer active.
	PromotionID string `json:"promotion_id,omitempty"`
}

// PromptAcceptedResponse
type PromptAcceptedResponse struct {
	// Durable submission state observed at admission or replay. queued means the turn is waiting for session execution; eligible text-only turns may also appear in the editable next-turn draft. canceled means the user removed a waiting draft item before it ran.
	Status string `json:"status"`
	// Durable idempotency identity of this prompt action.
	OperationID string `json:"operation_id"`
	// Durable message id of the transcript user row minted for this prompt. Clients correlate a submission with its transcript row by id.
	MessageID string `json:"message_id"`
	// Session event revision minted after the submission was admitted. Every session event with a greater revision reflects this submission, so the sender can treat the prompt as in flight until it applies one. Session events published earlier can still arrive after this response and describe the session before admission. 0 means the host publishes no session events.
	SessionRevision int64 `json:"session_revision"`
}

// PromptAttachmentPart Names an attachment the client already streamed to the upload route. Bodies never ride the prompt envelope, so this carries no bytes: the host re-derives filename and media type from the stored body, and the blob id is the only client-supplied value.
type PromptAttachmentPart struct {
	// Stable blob id returned by uploadAttachment
	BlobID string `json:"blob_id"`
}

// PromptRecovery
type PromptRecovery struct {
	// Continue established progress or retry an interrupted request without progress.
	Action string `json:"action"`
	// Last visible transcript message observed when choosing recovery. The host rejects stale actions.
	AfterMessageID string `json:"after_message_id"`
}

// PromptRequest
type PromptRequest struct {
	RecoveryContinuationID string `json:"recovery_continuation_id,omitempty"`
	// Bind or upgrade the session mode at admission.
	Mode *SessionMode `json:"mode,omitempty"`
	// Stable client mutation identity. An exact retry replays the original submission; reusing this id with different input is rejected with 409 idempotency_conflict.
	OperationID string `json:"operation_id"`
	// User prose; may be empty when attachments or references are present, or when the active workflow accepts an empty request
	Text     string          `json:"text"`
	Recovery *PromptRecovery `json:"recovery,omitempty"`
	// Handles for bodies already streamed to the attachment upload route — text, documents, and rasters alike. No bytes, no URLs, no paths.
	Attachments []PromptAttachmentPart `json:"attachments,omitempty"`
	// On-disk, artifact, and search-hit references; no bytes. Counted separately from uploaded attachments.
	References []PromptReferencePart `json:"references,omitempty"`
	// Typed managed-secret selections. Raw token syntax in text is rejected.
	Secrets []PromptSecretReferencePart `json:"secrets,omitempty"`
}

// PromptSecretReferencePart A typed selection of a managed-secret reference. It never carries protected bytes.
type PromptSecretReferencePart struct {
	// Value-free managed-secret reference returned by the host.
	Reference string `json:"reference"`
}

// PromptStreamChunk
type PromptStreamChunk struct {
	// Actual sampled completion tokens during an unreleased tool call. Absent when no tool call is being composed.
	ComposingTokens int `json:"composing_tokens,omitempty"`
	// Message text chunk
	Token string `json:"token"`
	// Selects replacement instead of append
	Reset bool `json:"reset,omitempty"`
	// Replaces the in-flight tool-call list when present
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	// True when this chunk terminates the stream
	Done bool `json:"done"`
}

// ProviderCapabilityEvidence
type ProviderCapabilityEvidence struct {
	State   string   `json:"state"`
	Sources []string `json:"sources,omitempty"`
}

// ProviderConnectionTest
type ProviderConnectionTest struct {
	// Structured outcome of the last explicit connection test.
	Status string       `json:"status"`
	Code   ApiErrorCode `json:"code,omitempty"`
	// User-facing summary of the last explicit connection test.
	Message string `json:"message,omitempty"`
	// RFC3339 timestamp when the explicit connection test completed.
	CheckedAt time.Time `json:"checked_at"`
}

// ProviderEvent
type ProviderEvent struct {
	ProviderID string `json:"provider_id"`
	Action     string `json:"action"`
}

// ProviderFeatures Transport-wide controls. Model assignment uses ProviderModelMeta.capabilities instead.
type ProviderFeatures struct {
	// True when the AI provider can make tool/function calls.
	ToolCalls bool `json:"tool_calls"`
	// True when the AI provider exposes a reasoning/thinking control.
	Thinking bool `json:"thinking"`
	// How the driver expresses prompt prefix caching on the wire. See docs/session.md § Prompt caching.
	PromptCache string `json:"prompt_cache"`
}

// ProviderKindListResponse
type ProviderKindListResponse struct {
	Kinds []ProviderKindTemplate `json:"kinds"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProviderKindListResponse) MarshalJSON() ([]byte, error) {
	type wire ProviderKindListResponse
	value := wire(v)
	if value.Kinds == nil {
		value.Kinds = []ProviderKindTemplate{}
	}
	return literaljson.Marshal(value)
}

// ProviderKindTemplate
type ProviderKindTemplate struct {
	Kind          string `json:"kind"`
	Label         string `json:"label"`
	BaseURL       string `json:"base_url"`
	EndpointStyle string `json:"endpoint_style,omitempty"`
	// True when instances of this kind need a Settings-saved API key.
	RequiresAPIKey bool `json:"requires_api_key"`
	// This kind's ambient credential chain when it has one (aws-sdk-chain, google-adc). Present with requires_api_key true means the user may choose between a stored key (default) and the ambient chain; present with requires_api_key false means the kind is ambient-only.
	AmbientAuth string `json:"ambient_auth,omitempty"`
	// Product host platforms this kind supports (macos, windows, linux). Empty or omitted means all platforms. Ship providers.yaml is SSOT.
	Platforms   []string            `json:"platforms,omitempty"`
	PickerGroup ProviderPickerGroup `json:"picker_group,omitempty"`
	// True when this kind's model ids are the person's deployment names, so a new instance needs at least one. Omitted means false.
	RequiresDeployments bool `json:"requires_deployments,omitempty"`
	// True when this kind's endpoint names the person's account. Omitted means false.
	RequiresAccountID bool `json:"requires_account_id,omitempty"`
	// True when the person chooses whether this kind's endpoint needs an API key. Omitted means false.
	APIKeyOptional bool `json:"api_key_optional,omitempty"`
}

// ProviderListResponse
type ProviderListResponse struct {
	Providers []ProviderMeta `json:"providers"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProviderListResponse) MarshalJSON() ([]byte, error) {
	type wire ProviderListResponse
	value := wire(v)
	if value.Providers == nil {
		value.Providers = []ProviderMeta{}
	}
	return literaljson.Marshal(value)
}

// ProviderMeta
type ProviderMeta struct {
	ID string `json:"id"`
	// Provider kind shared by related instances.
	Kind string `json:"kind"`
	// Human-facing display name for the AI provider instance.
	Label string `json:"label,omitempty"`
	// URL, SDK region, or empty derived value according to endpoint_style.
	BaseURL       string `json:"base_url,omitempty"`
	EndpointStyle string `json:"endpoint_style,omitempty"`
	// True when the provider can make API calls. Keyed AI providers require a non-empty credential saved via PUT /v1/providers/{provider_id}/credential (environment variables do not configure). Keyless providers need no credentials; bundled local generation also requires host admission. Ambient providers must resolve their declared credential chain. List membership is providers.local.yaml — Den does not keep a parallel hide allowlist.
	Configured bool `json:"configured"`
	// True when credentials are saved for this provider instance.
	CredentialPresent bool `json:"credential_present"`
	// Credential source selected for this instance; environment hints are never a source.
	CredentialSource string `json:"credential_source"`
	// When the provider last accepted this instance's credentials on a live call. Omitted until the host has observed an accepted call since the credentials last changed.
	CredentialVerifiedAt *time.Time `json:"credential_verified_at,omitempty"`
	// Outcome of the last explicit connection test for this instance's current configuration and credentials. Omitted until an explicit connection test runs after startup or the last configuration edit.
	LastConnectionTest *ProviderConnectionTest `json:"last_connection_test,omitempty"`
	// True when the AI provider needs a Settings-saved API key; false for keyless/local providers and for instances of an ambient_auth kind that selected the ambient credential chain. Catalog api_key_env is a docs hint only and does not auto-configure.
	RequiresAPIKey bool `json:"requires_api_key"`
	// Names the credential chain this kind can authenticate with instead of a stored key (aws-sdk-chain, google-adc). Empty when a stored key is the only way in. Setting requires_api_key false on an instance of such a kind selects the ambient chain — there is no separate credential-mode field.
	AmbientAuth string `json:"ambient_auth,omitempty"`
	// Generation concurrency override. An omitted override uses the provider default.
	MaxConcurrentRequests *int `json:"max_concurrent_requests,omitempty"`
	// True while this instance is trusted with detected credentials, so a request to it raises no secret card and sends the detected value unchanged. Transcript redaction, managed-secret references, and the credential vault are unaffected. The decision is bound to the resolved destination (kind, endpoint, endpoint style, ambient auth); changing any of those withdraws it. Omitted means false.
	SecretScreenTrusted bool `json:"secret_screen_trusted,omitempty"`
	// Product host platforms this kind supports (macos, windows, linux). Empty or omitted means all platforms. Ship providers.yaml is SSOT; the host omits unsupported kinds/instances from list projections.
	Platforms []string            `json:"platforms,omitempty"`
	Features  ProviderFeatures    `json:"features"`
	Models    []ProviderModelMeta `json:"models"`
	// Explicit model or deployment rows stored for this provider instance before live availability is applied.
	ConfiguredModels []ProviderModelMeta `json:"configured_models,omitempty"`
	UsageQuota       *ProviderUsageQuota `json:"usage_quota,omitempty"`
	// True when the provider is configured and has at least one ConversationEligible model with positive capability evidence for at least one policy slot, after role exclusions (exists-slot).
	ReadyToAssign bool `json:"ready_to_assign,omitempty"`
	// True when this kind is mapped to models.dev and a usable modelfeed document is present (catalog-first merge).
	CatalogAuthoritative bool `json:"catalog_authoritative,omitempty"`
	// models.dev document freshness for catalog merge.
	CatalogStatus string `json:"catalog_status,omitempty"`
	// True when this provider uses the bundled local generation runtime (derived from provider-kinds.yaml), independent of local_runtime status availability.
	BundledRuntime bool                   `json:"bundled_runtime,omitempty"`
	LocalRuntime   *LocalGenerationStatus `json:"local_runtime,omitempty"`
	PickerGroup    ProviderPickerGroup    `json:"picker_group,omitempty"`
	// Live /models discovery outcome for this list projection.
	DiscoveryStatus string `json:"discovery_status,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ProviderMeta) MarshalJSON() ([]byte, error) {
	type wire ProviderMeta
	value := wire(v)
	if value.Models == nil {
		value.Models = []ProviderModelMeta{}
	}
	return literaljson.Marshal(value)
}

// ProviderModelCapabilities
type ProviderModelCapabilities struct {
	Chat             ProviderCapabilityEvidence `json:"chat"`
	Streaming        ProviderCapabilityEvidence `json:"streaming"`
	Tools            ProviderCapabilityEvidence `json:"tools"`
	Vision           ProviderCapabilityEvidence `json:"vision"`
	Reasoning        ProviderCapabilityEvidence `json:"reasoning"`
	StructuredOutput ProviderCapabilityEvidence `json:"structured_output"`
	// Whether the route caches prompt prefixes on request markers; a proxy such as LiteLLM reports it per model
	PromptCaching ProviderCapabilityEvidence `json:"prompt_caching"`
}

// ProviderModelConfig
type ProviderModelConfig struct {
	ID                 string                     `json:"id"`
	InputPer1KNanoUSD  *int64                     `json:"input_per_1k_nano_usd,omitempty"`
	OutputPer1KNanoUSD *int64                     `json:"output_per_1k_nano_usd,omitempty"`
	PricedAs           string                     `json:"priced_as,omitempty"`
	ContextLength      int                        `json:"context_length,omitempty"`
	Capabilities       *ProviderModelCapabilities `json:"capabilities,omitempty"`
}

// ProviderModelMeta
type ProviderModelMeta struct {
	Thinking           ThinkingCapabilities `json:"thinking,omitempty"`
	ID                 string               `json:"id"`
	InputPer1KNanoUSD  *int64               `json:"input_per_1k_nano_usd,omitempty"`
	OutputPer1KNanoUSD *int64               `json:"output_per_1k_nano_usd,omitempty"`
	// Underlying catalog model id used to price a customer-named deployment.
	PricedAs string `json:"priced_as,omitempty"`
	// The model's usable context window in tokens when known (pinned in config or discovered from the host); omitted when unknown.
	ContextLength int                       `json:"context_length,omitempty"`
	Capabilities  ProviderModelCapabilities `json:"capabilities"`
	Eligibility   ModelRoleEligibilitySet   `json:"eligibility"`
}

// ProviderProbeResult
type ProviderProbeResult struct {
	OK        bool         `json:"ok"`
	Code      ApiErrorCode `json:"code,omitempty"`
	Message   string       `json:"message,omitempty"`
	LatencyMs int64        `json:"latency_ms,omitempty"`
}

// ProviderUsageQuota
type ProviderUsageQuota struct {
	// Provider-native usage unit (e.g. neurons for Cloudflare Workers AI).
	Unit string `json:"unit"`
	// Consumption in unit for the current quota window.
	Used float64 `json:"used"`
	// Included allowance in unit for the current quota window.
	Limit float64 `json:"limit"`
	// True when the provider publishes a recurring daily included allowance (for example Cloudflare Workers AI daily neurons) rather than a hard lifetime cap.
	ProviderDailyAllowance bool `json:"provider_daily_allowance,omitempty"`
	// RFC3339 timestamp when the quota window resets.
	ResetsAt string `json:"resets_at,omitempty"`
	// Estimated USD overage in nano-USD for usage above the included daily allowance when applicable.
	OverageNanoUSD *int64 `json:"overage_nano_usd,omitempty"`
}

// PutProjectSourceRequest In-app editor save of one project file (full replacement content).
type PutProjectSourceRequest struct {
	// Stable mutation identity; exact retries return the original result and conflicting reuse returns 409 idempotency_conflict.
	OperationID string `json:"operation_id"`
	// Repo-relative path (slash-separated) of an existing file
	Path string `json:"path"`
	// Attached root the save lands on; omitted searches every root primary-first
	RootID string `json:"root_id"`
	// Full replacement UTF-8 editor text without a byte-order mark. Decoded text is bounded to 8 MiB to allow UTF-16 expansion; the encoded file, including its byte-order mark, must fit 4 MiB. The JSON envelope permits escaping of the full supported content.
	Content string `json:"content"`
	// Exact encoding from the matching read. The host restores UTF-8 and
	// UTF-16 byte-order marks when named by the encoding. Any missing or
	// unsupported value is 400.
	Encoding SourceEncoding `json:"encoding"`
	// sha256 reported by the read (or previous save) this edit was based
	// on; mismatched on-disk content refuses the save with 409
	// source_write_conflict.
	BaseSHA256 string `json:"base_sha256"`
}

// QueueDraft Editable projection of eligible text-only turns waiting to run.
type QueueDraft struct {
	QueueItems []QueueItem `json:"queue_items"`
	// When true, round-end draining is suppressed (either because the user paused the queue or because at least one window holds an arranging hold).
	Hold bool `json:"hold"`
	// Window client_ids that currently hold an arranging hold on the queue. Stored beside the pause so holds survive host restarts; cleared per window when arranging ends, or all at once when the user resumes or sends the queue or when the last waiting message is removed.
	ArrangingClients []string `json:"arranging_clients,omitempty"`
	// True while the head item or linked head group is reserved for delivery into the active turn at its next safe boundary. Reserved items cannot be edited until they land, or until the reservation is released with cancel_send. A running loop only reaches that boundary between provider calls and tool batches, so a reservation can wait — indefinitely, while a tool approval is parked — and cancel_send is the way back.
	Sending  bool   `json:"sending"`
	Revision uint64 `json:"revision"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v QueueDraft) MarshalJSON() ([]byte, error) {
	type wire QueueDraft
	value := wire(v)
	if value.QueueItems == nil {
		value.QueueItems = []QueueItem{}
	}
	return literaljson.Marshal(value)
}

// QueueEvent
type QueueEvent struct {
	Revision uint64 `json:"revision"`
}

// QueueItem
type QueueItem struct {
	// Durable prompt submission id for the waiting turn.
	ID string `json:"id"`
	// Person who sent this message. Linked items share one sender.
	SubmittedBy string `json:"submitted_by"`
	Text        string `json:"text"`
	// Shared id for "linked" items that drain together as one coalesced turn. Absent when the item drains as its own turn.
	GroupID   string `json:"group_id,omitempty"`
	CreatedAt string `json:"created_at"`
}

// QueueMutateRequest
type QueueMutateRequest struct {
	// Upgrade the session to Agent when sending queued prompts.
	Mode *SessionMode  `json:"mode,omitempty"`
	Op   QueueMutateOp `json:"op"`
	// Queue revision the mutation was authored against; stale mutations are rejected atomically.
	ExpectedRevision uint64   `json:"expected_revision"`
	ItemIDs          []string `json:"item_ids,omitempty"`
	Hold             *bool    `json:"hold,omitempty"`
	// When true on op "hold", toggles the arranging hold owned by client_id while that window arranges waiting prompts; it survives host restarts and leaves any explicit pause or other windows' holds unchanged.
	Transient bool `json:"transient,omitempty"`
	// Window client_id owning an arranging hold when op is "hold" and transient is true.
	ClientID string `json:"client_id,omitempty"`
	// Replacement message body for op "update" (targets item_ids[0]).
	Text *string `json:"text,omitempty"`
}

// ReadOutlineResponse
type ReadOutlineResponse struct {
	Path             string      `json:"path"`
	Mode             string      `json:"mode"`
	OutlineKind      OutlineKind `json:"outline_kind,omitempty"`
	OutlineSource    string      `json:"outline_source,omitempty"`
	TotalLines       int         `json:"total_lines"`
	LogDigest        *LogDigest  `json:"log_digest,omitempty"`
	TruncationBanner string      `json:"truncation_banner,omitempty"`
}

// RedactedSpan One replacement in this message copy. Offsets index the redacted string, and length is the marker's own width — the placeholder or the capability reference — never the width of the value it replaced, so a span can be marked without disclosing how long the original was.
type RedactedSpan struct {
	// Dotted path of the redacted field within this message, such as content, tool_result.content, or tool_calls.0.args.command.
	Field string `json:"field"`
	// Rune offset of the marker within the redacted field value.
	Start int `json:"start"`
	// Rune length of the marker.
	Length int             `json:"length"`
	Kind   RedactionKind   `json:"kind"`
	Source RedactionSource `json:"source,omitempty"`
	// Catalog rule identity, when a shape rule named the value.
	RuleID string `json:"rule_id,omitempty"`
	// Human-readable rule name for presentation.
	RuleTitle string `json:"rule_title,omitempty"`
}

// ReissueHomeStartFirstPromptRequest
type ReissueHomeStartFirstPromptRequest struct {
	ExpectedRevision int64 `json:"expected_revision"`
	// The first-prompt operation being replaced.
	OperationID string `json:"operation_id"`
	// Fresh operation the changed first prompt will use.
	ReplacementOperationID string `json:"replacement_operation_id"`
}

// RenameProjectSourceRequest Same-root rename or move of one file or folder. Missing parent folders
// on to are created. Cross-root moves are refused.
type RenameProjectSourceRequest struct {
	// Stable mutation identity; exact retries return the original result and conflicting reuse returns 409 idempotency_conflict.
	OperationID string `json:"operation_id"`
	// Attached root both paths must stay under; omitted uses the primary root
	RootID string `json:"root_id,omitempty"`
	// Worker workspace selector; always refused with 403 source_read_only.
	WorkspaceKey string `json:"workspace_key,omitempty"`
	// Existing root-relative path to rename or move
	From string `json:"from"`
	// Destination root-relative path in the same root; must not already exist
	To string `json:"to"`
}

// ReplaceEditorDocumentRequest
type ReplaceEditorDocumentRequest struct {
	// Invoking replica's state vector, which requests an exact command transition for its document undo history; null records no transition.
	HistoryVector []byte `json:"history_vector"`
	// Focused chat when this change was authored; null when unaffiliated. The host records the chat's turn at acceptance and drops a chat it cannot place instead of refusing the change.
	SessionID   *string `json:"session_id"`
	OperationID string  `json:"operation_id"`
	// Invoking editor client.
	ClientID string `json:"client_id"`
	// Document revision the update was authored against.
	ExpectedRevision int64 `json:"expected_revision"`
	// Replacement draft text; CRLF is normalized to LF. Decoded text must fit 8 MiB and the file serialized with the document encoding and requested line endings must fit 4 MiB. Invalid or oversize content returns 400 invalid_request without changing the draft or revision. The JSON envelope permits escaping of the full supported content.
	Content string `json:"content"`
	// Line ending to use on save.
	EOL string `json:"eol"`
	// Whether the draft represents mixed line endings.
	MixedEOL bool `json:"mixed_eol"`
}

// ReplaceEditorDocumentRetentionRequest
type ReplaceEditorDocumentRetentionRequest struct {
	ClientID string `json:"client_id"`
	// Live client identities from the native window inventory or browser window locks. Must include client_id. Only orphan references in the calling client’s window or browser namespace are swept; send null until the inventory is ready.
	RetainedClients []string `json:"retained_clients"`
	DocumentIds     []string `json:"document_ids"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ReplaceEditorDocumentRetentionRequest) MarshalJSON() ([]byte, error) {
	type wire ReplaceEditorDocumentRetentionRequest
	value := wire(v)
	if value.DocumentIds == nil {
		value.DocumentIds = []string{}
	}
	return literaljson.Marshal(value)
}

// ReplaceManagedSecretValueRequest Puts new bytes behind an unchanged reference, or restores a capability whose stored value went missing. Supported agent tooling already holding the reference keeps working. Only Painted Wolf's protected copy changes: this does not modify a project file, rotate an external credential, revoke it, or activate the replacement at its provider. The replaced value is retired, not deleted: its bytes stay readable to provider screening so a credential the agent has already seen keeps being redacted, but a retired value never resolves again.
type ReplaceManagedSecretValueRequest struct {
	// The new credential. Never echoed back. Named so the host's own request-capture scrubber redacts it by name. It holds the same length floor as minting: a replacement the screen could not recognize would silently retire a protection that worked.
	SecretValue string `json:"secret_value"`
}

// ReplaceProjectViewRequest What one window of this person shows of the project right now. Every surface is present; one the window does not show is null, and a window that shows none of them, or is hidden, withdraws its report. Reports expire unless renewed.
type ReplaceProjectViewRequest struct {
	ClientID string `json:"client_id"`
	// The window has keyboard focus.
	Focused  bool                `json:"focused"`
	Editor   *ViewReportEditor   `json:"editor"`
	Preview  *ViewReportPreview  `json:"preview"`
	Diff     *ViewReportPath     `json:"diff"`
	Folder   *ViewReportPath     `json:"folder"`
	Search   *ViewReportSearch   `json:"search"`
	Findings []ViewReportFinding `json:"findings"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ReplaceProjectViewRequest) MarshalJSON() ([]byte, error) {
	type wire ReplaceProjectViewRequest
	value := wire(v)
	if value.Findings == nil {
		value.Findings = []ViewReportFinding{}
	}
	return literaljson.Marshal(value)
}

// RepoBrief Project orientation summary — languages detected by content via enry, listed in dominant-bytes order.
type RepoBrief struct {
	Languages   []string   `json:"languages"`
	FileCount   int        `json:"file_count"`
	Layout      RepoLayout `json:"layout,omitempty"`
	GeneratedAt time.Time  `json:"generated_at"`
	// The orientation is warming or belongs to an older observed source generation.
	Refreshing bool `json:"refreshing,omitempty"`
	// The observed file population has incomplete coverage, including settled budget omissions or failures. Zero files cannot establish an empty repository when this is true.
	Incomplete bool `json:"incomplete,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v RepoBrief) MarshalJSON() ([]byte, error) {
	type wire RepoBrief
	value := wire(v)
	if value.Languages == nil {
		value.Languages = []string{}
	}
	return literaljson.Marshal(value)
}

// RepoLayout Orientation-tier layout sample — Files for tiny repos, TopLevel for small/medium.
type RepoLayout struct {
	// Tiny tier — full repo-relative file paths.
	Files []string `json:"files,omitempty"`
	// Small/medium tier — top-level dirs (trailing /) and promoted root files.
	TopLevel []string `json:"top_level,omitempty"`
}

// ReserveHomeStartRequest
type ReserveHomeStartRequest struct {
	Choices HomeStartChoices `json:"choices"`
}

// ResolveEditorDocumentRequest
type ResolveEditorDocumentRequest struct {
	// Invoking replica's state vector. Requests an exact command transition for its document undo history.
	HistoryVector []byte `json:"history_vector,omitempty"`
	// Focused chat when this change was authored; omitted when unaffiliated. The host records the chat's turn at acceptance and drops a chat it cannot place instead of refusing the change.
	SessionID        string `json:"session_id,omitempty"`
	ClientID         string `json:"client_id"`
	OperationID      string `json:"operation_id"`
	ExpectedRevision int64  `json:"expected_revision"`
	DiskSHA256       string `json:"disk_sha256"`
	Content          string `json:"content"`
	EOL              string `json:"eol"`
}

// ResolveMessageNavigationRequest
type ResolveMessageNavigationRequest struct {
	MessageID     string `json:"message_id"`
	ContentSHA256 string `json:"content_sha256"`
	ReferenceID   string `json:"reference_id,omitempty"`
	// Validate this candidate of the stored ambiguous reference; requires reference_id.
	CandidateIndex *int `json:"candidate_index,omitempty"`
}

// ResolveSocketGrantRequest Resolve one absolute socket path for the deliberate Settings create flow before confirmation. No grant is written.
type ResolveSocketGrantRequest struct {
	SocketPath string `json:"socket_path"`
}

// ResolveSocketGrantResponse
type ResolveSocketGrantResponse struct {
	ApprovedPath       string                    `json:"approved_path"`
	ResolvedPath       string                    `json:"resolved_path"`
	EffectiveAuthority SocketCapabilityAuthority `json:"effective_authority"`
	AuthorityWarning   string                    `json:"authority_warning"`
}

// ResolveUserFeedbackRequest
type ResolveUserFeedbackRequest struct {
	ExpectedRevision int64                       `json:"expected_revision"`
	Response         string                      `json:"response"`
	Secrets          []PromptSecretReferencePart `json:"secrets,omitempty"`
}

// ResolveUserSecretRequest
type ResolveUserSecretRequest struct {
	ExpectedRevision int64 `json:"expected_revision"`
	// Raw value delivered only to protected storage; never returned. The floor is the length the outbound screen can recognize; a shorter answer is refused rather than protected in name only.
	SecretValue string `json:"secret_value"`
}

// ResolveWorkflowDecisionRequest
type ResolveWorkflowDecisionRequest struct {
	ExpectedRevision int64                       `json:"expected_revision"`
	Choice           string                      `json:"choice,omitempty"`
	Choices          []string                    `json:"choices,omitempty"`
	Comment          string                      `json:"comment,omitempty"`
	Secrets          []PromptSecretReferencePart `json:"secrets,omitempty"`
}

// RestoreWorkerWorkspaceResponse Outcome of an explicit person-initiated worker workspace restore.
type RestoreWorkerWorkspaceResponse struct {
	Descriptor WorkerWorkspaceDescriptor `json:"descriptor"`
	// True when an evicted tree was rebuilt; false when the tree was already present.
	Restored bool `json:"restored"`
	// Current opaque incarnation token for the workspace.
	Incarnation string `json:"incarnation"`
	// Opaque baseline paths with no stand-in on disk that could not be restored.
	UnavailableFiles []string `json:"unavailable_files"`
	// Opaque baseline paths where the project's current copy stood in.
	SubstitutedFiles []string `json:"substituted_files"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v RestoreWorkerWorkspaceResponse) MarshalJSON() ([]byte, error) {
	type wire RestoreWorkerWorkspaceResponse
	value := wire(v)
	if value.UnavailableFiles == nil {
		value.UnavailableFiles = []string{}
	}
	if value.SubstitutedFiles == nil {
		value.SubstitutedFiles = []string{}
	}
	return literaljson.Marshal(value)
}

// RetainedComparisonSource
type RetainedComparisonSource struct {
	Kind       string                   `json:"kind"`
	ViewID     string                   `json:"view_id"`
	Comparison SourceRetainedComparison `json:"comparison"`
	// The recorded outside file ID. Use without root_id or path.
	FileID     string `json:"file_id,omitempty"`
	RootID     string `json:"root_id,omitempty"`
	WorktreeID string `json:"worktree_id,omitempty"`
	Path       string `json:"path,omitempty"`
}

// RetainedReplica State the client already holds, from a live replica or from the synchronized checkpoint it preserved. When it names the current document and epoch, crdt_update carries only the state missing from state_vector and base_content is omitted for a matching base_sha256 (a client without the saved text sends an empty hash, which never matches); otherwise the response is a full snapshot.
type RetainedReplica struct {
	DocumentID  string `json:"document_id"`
	Epoch       int64  `json:"epoch"`
	StateVector []byte `json:"state_vector"`
	BaseSHA256  string `json:"base_sha256"`
}

// RevertEditorDocumentChangeRequest
type RevertEditorDocumentChangeRequest struct {
	// Invoking replica's state vector. Requests an exact command transition for its document undo history.
	HistoryVector []byte `json:"history_vector,omitempty"`
	// Focused chat when this change was authored; omitted when unaffiliated. The host records the chat's turn at acceptance and drops a chat it cannot place instead of refusing the change.
	SessionID   string `json:"session_id,omitempty"`
	ClientID    string `json:"client_id"`
	OperationID string `json:"operation_id"`
	Epoch       int64  `json:"epoch"`
}

// ReviewSettingsResponse
type ReviewSettingsResponse struct {
	Scope SettingsScope `json:"scope"`
	// Effective review rules for this scope.
	ReviewPaths []ContentReviewRule `json:"review_paths"`
	// Rules owned directly by the requested scope (editable layer).
	OwnedReviewPaths []ContentReviewRule `json:"owned_review_paths"`
	// Rules of the layers below, which also apply.
	InheritedReviewPaths []InheritedContentReviewRule `json:"inherited_review_paths"`
	// Files a person left out of review from an edit's card. Empty on global scope.
	Skips []ContentReviewSkip `json:"skips"`
	// Canonical digest of owned_review_paths for optimistic concurrency on PATCH.
	Revision   string   `json:"revision,omitempty"`
	MergedFrom []string `json:"merged_from"`
	// Present on project scope when the project's review.yaml could not be applied. Every edit asks for review until it is fixed, and the project's review settings cannot be saved until then.
	Rejected []ProjectSettingsRejectedRow `json:"rejected,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ReviewSettingsResponse) MarshalJSON() ([]byte, error) {
	type wire ReviewSettingsResponse
	value := wire(v)
	if value.ReviewPaths == nil {
		value.ReviewPaths = []ContentReviewRule{}
	}
	if value.OwnedReviewPaths == nil {
		value.OwnedReviewPaths = []ContentReviewRule{}
	}
	if value.InheritedReviewPaths == nil {
		value.InheritedReviewPaths = []InheritedContentReviewRule{}
	}
	if value.Skips == nil {
		value.Skips = []ContentReviewSkip{}
	}
	if value.MergedFrom == nil {
		value.MergedFrom = []string{}
	}
	return literaljson.Marshal(value)
}

// ReviewedComparisonSource
type ReviewedComparisonSource struct {
	Kind                   string `json:"kind"`
	FileID                 string `json:"file_id"`
	ReviewedThroughOrdinal int64  `json:"reviewed_through_ordinal"`
}

// RevokeApprovalGrantsRequest One bulk revoke for the Saved approvals group actions (revoke all, clear expired, revoke missing). Each id resolves independently. Accepts grant_ lease ids and quiet_ ask-quiet ids.
type RevokeApprovalGrantsRequest struct {
	IDs []string `json:"ids"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v RevokeApprovalGrantsRequest) MarshalJSON() ([]byte, error) {
	type wire RevokeApprovalGrantsRequest
	value := wire(v)
	if value.IDs == nil {
		value.IDs = []string{}
	}
	return literaljson.Marshal(value)
}

// RevokeApprovalGrantsResponse
type RevokeApprovalGrantsResponse struct {
	Results []ApprovalGrantRevokeResult `json:"results"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v RevokeApprovalGrantsResponse) MarshalJSON() ([]byte, error) {
	type wire RevokeApprovalGrantsResponse
	value := wire(v)
	if value.Results == nil {
		value.Results = []ApprovalGrantRevokeResult{}
	}
	return literaljson.Marshal(value)
}

// RevokeElevatedAccessResponse
type RevokeElevatedAccessResponse struct {
	Results   []ElevatedAccessRevokeResult `json:"results"`
	Remaining ElevatedAccessSummary        `json:"remaining"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v RevokeElevatedAccessResponse) MarshalJSON() ([]byte, error) {
	type wire RevokeElevatedAccessResponse
	value := wire(v)
	if value.Results == nil {
		value.Results = []ElevatedAccessRevokeResult{}
	}
	return literaljson.Marshal(value)
}

// RewindIssue
type RewindIssue struct {
	RootID string `json:"root_id"`
	Path   string `json:"path"`
	// Structured reason the host cannot safely reverse a source effect.
	Code string `json:"code"`
}

// RewindPreviewFile
type RewindPreviewFile struct {
	RootID     string `json:"root_id"`
	Path       string `json:"path"`
	TargetPath string `json:"target_path"`
}

// RewindPreviewRequest
type RewindPreviewRequest struct {
	MessageID string `json:"message_id"`
}

// RewindPreviewResponse
type RewindPreviewResponse struct {
	PlanDigest            string              `json:"plan_digest"`
	Files                 []RewindPreviewFile `json:"files"`
	Issues                []RewindIssue       `json:"issues"`
	TruncatedMessageCount int                 `json:"truncated_message_count"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v RewindPreviewResponse) MarshalJSON() ([]byte, error) {
	type wire RewindPreviewResponse
	value := wire(v)
	if value.Files == nil {
		value.Files = []RewindPreviewFile{}
	}
	if value.Issues == nil {
		value.Issues = []RewindIssue{}
	}
	return literaljson.Marshal(value)
}

// RewindSessionRequest
type RewindSessionRequest struct {
	// Durable identity for this rewind; exact retries replay the committed result.
	OperationID string `json:"operation_id"`
	// The visible user message to rewind to. Only a user ask that is not an internal host kick, workflow boundary, or continuation is eligible; anything else is rejected with rewind_anchor_ineligible.
	MessageID string `json:"message_id"`
	// Digest returned by the preview; a changed plan is rejected.
	PlanDigest string     `json:"plan_digest"`
	Mode       RewindMode `json:"mode,omitempty"`
}

// RewindSessionResponse
type RewindSessionResponse struct {
	// Root-relative paths changed by reversing the entire selected suffix. Missing exact history and conflicting later contributions block the whole rewind before files or transcript rows change.
	RestoredPaths []string `json:"restored_paths"`
	// Transcript rows removed, counting the anchor itself
	TruncatedMessageCount int `json:"truncated_message_count"`
	// The anchor ask's user-authoritative prose only (never attachment fences). Den's Edit flow preloads the composer from this rather than reading the row it just asked the host to delete.
	RestoredPrompt string `json:"restored_prompt,omitempty"`
	// The anchor's mixed-origin content parts so Edit can restage attachment and reference chips after the transcript row is removed.
	RestoredContentParts []MessageContentPart `json:"restored_content_parts,omitempty"`
	// Visual artifact ids linked on the anchor ask for Edit restage.
	RestoredArtifactIDs []string `json:"restored_artifact_ids,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v RewindSessionResponse) MarshalJSON() ([]byte, error) {
	type wire RewindSessionResponse
	value := wire(v)
	if value.RestoredPaths == nil {
		value.RestoredPaths = []string{}
	}
	return literaljson.Marshal(value)
}

// SaveEditorDocumentRequest
type SaveEditorDocumentRequest struct {
	// Focused chat when this change was authored; omitted when unaffiliated. The host records the chat's turn at acceptance and drops a chat it cannot place instead of refusing the change.
	SessionID string `json:"session_id,omitempty"`
	// Invoking editor client.
	ClientID string `json:"client_id"`
	// Document revision the command was authored against.
	ExpectedRevision int64 `json:"expected_revision"`
	// Stable mutation identity; an exact retry returns the original saved document and reusing this id with different save input returns 409 idempotency_conflict.
	OperationID string `json:"operation_id"`
}

// ScanAgentBudget
type ScanAgentBudget struct {
	MinSeverity          string `json:"min_severity,omitempty"`
	MaxHintsPerInjection int    `json:"max_hints_per_injection,omitempty"`
	DedupeBy             string `json:"dedupe_by,omitempty"`
}

// ScanDelta Comparison of a path-scoped scan with its base generation. Complete comparisons contain counts; unavailable comparisons contain a reason and no counts. Unavailable history does not reduce current scan coverage. In a complete comparison, unavailable_paths names files that the scan did not read in full and that had findings in the base generation; the counts leave those findings out unless the scan reported them again.
type ScanDelta struct {
	BaseSnapshotID    string           `json:"base_snapshot_id"`
	Status            string           `json:"status"`
	Counts            *ScanDeltaCounts `json:"counts,omitempty"`
	UnavailableReason string           `json:"unavailable_reason,omitempty"`
	UnavailablePaths  []string         `json:"unavailable_paths,omitempty"`
}

// ScanDeltaCounts
type ScanDeltaCounts struct {
	Introduced int `json:"introduced"`
	Fixed      int `json:"fixed"`
	Persisted  int `json:"persisted"`
}

// ScanExecutionManifest
type ScanExecutionManifest struct {
	SchemaVersion         string            `json:"schema_version"`
	ScannerID             string            `json:"scanner_id"`
	Engine                string            `json:"engine"`
	EngineVersion         string            `json:"engine_version,omitempty"`
	EngineSHA256          string            `json:"engine_sha256,omitempty"`
	Driver                string            `json:"driver"`
	ScopeKind             string            `json:"scope_kind"`
	ParserID              string            `json:"parser_id,omitempty"`
	MapperID              string            `json:"mapper_id,omitempty"`
	DefinitionFingerprint string            `json:"definition_fingerprint"`
	RulesSHA256           string            `json:"rules_sha256,omitempty"`
	ExclusionsSHA256      string            `json:"exclusions_sha256,omitempty"`
	FingerprintScheme     string            `json:"fingerprint_scheme"`
	Runtime               ScanRuntimePolicy `json:"runtime"`
}

// ScanGuidanceSummary
type ScanGuidanceSummary struct {
	Code     string               `json:"code"`
	Message  string               `json:"message"`
	Fix      string               `json:"fix,omitempty"`
	Severity ScanGuidanceSeverity `json:"severity,omitempty"`
	RuleID   string               `json:"rule_id,omitempty"`
	File     string               `json:"file,omitempty"`
	Line     int                  `json:"line,omitempty"`
	Count    int                  `json:"count,omitempty"`
}

// ScanIgnoredFinding A finding one of the project's ignore entries covered. The finding stays in the scan's set; this says which decision kept it out of the agent's view, and why.
type ScanIgnoredFinding struct {
	Fingerprint string `json:"fingerprint,omitempty"`
	RuleID      string `json:"rule_id,omitempty"`
	File        string `json:"file,omitempty"`
	EntryID     string `json:"entry_id,omitempty"`
	// The predicates the entry decided on, in the ignore file's own vocabulary, so a reader can find the entry without opening it.
	MatchedOn string `json:"matched_on,omitempty"`
	Reason    string `json:"reason"`
	ExpiresOn string `json:"expires_on,omitempty"`
}

// ScanProgress How far a chunked scan has come. An engine receives the generation's files in bounded invocations; `completed` counts the invocations done out of `chunks`, over `files` in total. Present only while a scan runs in more than one invocation.
type ScanProgress struct {
	Chunks    int `json:"chunks"`
	Completed int `json:"completed"`
	Files     int `json:"files"`
}

// ScanQueryRequest
type ScanQueryRequest struct {
	// Normalized finding level (critical, high, medium, low, info).
	Level string `json:"level,omitempty"`
	// properties.lycaon.kind (sast, sca, secret, container, custom).
	Kind string `json:"kind,omitempty"`
	// OSV, CVE, or GHSA identifier.
	AdvisoryID string `json:"advisory_id,omitempty"`
	// Exact fingerprints.primary match.
	Fingerprint string `json:"fingerprint,omitempty"`
	RuleID      string `json:"rule_id,omitempty"`
	// Location uri prefix.
	Path string `json:"path,omitempty"`
	// Hint code (properties.lycaon.hint_code).
	Code string `json:"code,omitempty"`
	// Opaque pagination cursor.
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitempty"`
	Dedupe bool   `json:"dedupe,omitempty"`
	// Only findings this scanner series first observed at or after this time.
	IntroducedSinceAt *time.Time `json:"introduced_since_at,omitempty"`
	// Also return findings this series recorded as fixed at or after this time, in fixed_findings.
	FixedSinceAt *time.Time `json:"fixed_since_at,omitempty"`
}

// ScanQueryResponse
type ScanQueryResponse struct {
	ScanID     string                `json:"scan_id"`
	Findings   []SecurityFinding     `json:"findings,omitempty"`
	Guidance   []ScanGuidanceSummary `json:"guidance"`
	TotalMatch int                   `json:"total_match"`
	Truncated  bool                  `json:"truncated,omitempty"`
	NextCursor string                `json:"next_cursor,omitempty"`
	// True when finding details for the scan were removed by retention or are otherwise unavailable, so an empty match list does not mean zero findings.
	DetailsUnavailable bool `json:"details_unavailable,omitempty"`
	// Findings fixed since the requested time, as they were last observed.
	FixedFindings []SecurityFinding `json:"fixed_findings,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ScanQueryResponse) MarshalJSON() ([]byte, error) {
	type wire ScanQueryResponse
	value := wire(v)
	if value.Guidance == nil {
		value.Guidance = []ScanGuidanceSummary{}
	}
	return literaljson.Marshal(value)
}

// ScanRuntimePolicy
type ScanRuntimePolicy struct {
	// Runtime after which the scan is reported as long-running but continues.
	SoftLimitMs int `json:"soft_limit_ms"`
	// Optional terminal runtime ceiling for one immutable generation. Zero allows the scan to finish without a runtime deadline; owner cancellation still applies.
	HardLimitMs int `json:"hard_limit_ms"`
	// Weighted CPU admission units reserved while the scanner runs.
	CPUUnits int `json:"cpu_units"`
	// Scanner-internal worker limit.
	Parallelism int `json:"parallelism"`
}

// ScanWarning
type ScanWarning struct {
	Kind    ScanWarningKind `json:"kind"`
	RuleID  string          `json:"rule_id,omitempty"`
	File    string          `json:"file,omitempty"`
	Message string          `json:"message,omitempty"`
	// Structured construct code from the engine or source parser; never inferred from diagnostic text.
	Construct   string `json:"construct,omitempty"`
	StartLine   int    `json:"start_line,omitempty"`
	StartColumn int    `json:"start_column,omitempty"`
}

// ScanWarningSummary
type ScanWarningSummary struct {
	Kind  ScanWarningKind `json:"kind"`
	Count int             `json:"count"`
	Files int             `json:"files"`
	Rules int             `json:"rules"`
}

// ScannerCatalogEntry
type ScannerCatalogEntry struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// The CLI the user must install; the host ships no scanner binaries
	Binary     string         `json:"binary"`
	Categories []ScanCategory `json:"categories"`
	Hint       string         `json:"hint,omitempty"`
	// Command that installs the binary, e.g. brew install trivy
	Install string `json:"install,omitempty"`
	DocsURL string `json:"docs_url,omitempty"`
	// Env var names the tool needs (never values)
	Env []string `json:"env,omitempty"`
	// Argv joined without expanding tokens
	CommandSummary string `json:"command_summary,omitempty"`
	// Already present in the user scanner catalog
	Added bool `json:"added"`
	// PATH hit; the install check is the authoritative probe
	BinaryFound bool `json:"binary_found"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ScannerCatalogEntry) MarshalJSON() ([]byte, error) {
	type wire ScannerCatalogEntry
	value := wire(v)
	if value.Categories == nil {
		value.Categories = []ScanCategory{}
	}
	return literaljson.Marshal(value)
}

// ScannerCatalogResponse
type ScannerCatalogResponse struct {
	Scanners []ScannerCatalogEntry `json:"scanners"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ScannerCatalogResponse) MarshalJSON() ([]byte, error) {
	type wire ScannerCatalogResponse
	value := wire(v)
	if value.Scanners == nil {
		value.Scanners = []ScannerCatalogEntry{}
	}
	return literaljson.Marshal(value)
}

// ScannerCheckResponse
type ScannerCheckResponse struct {
	Rows []ScannerCheckRow `json:"rows"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ScannerCheckResponse) MarshalJSON() ([]byte, error) {
	type wire ScannerCheckResponse
	value := wire(v)
	if value.Rows == nil {
		value.Rows = []ScannerCheckRow{}
	}
	return literaljson.Marshal(value)
}

// ScannerCheckRow
type ScannerCheckRow struct {
	ScannerID string `json:"scanner_id"`
	OK        bool   `json:"ok"`
	// Tool version line on success, or the failure reason
	Detail string `json:"detail,omitempty"`
	// Separates not-installed from installed-but-broken
	BinaryFound bool `json:"binary_found"`
}

// ScannerListResponse
type ScannerListResponse struct {
	Scanners []ScannerSummary `json:"scanners"`
	// Rows of the user or project scanners.yaml the merge refused, keyed by scanner id; a row that named no id is keyed by the empty string. A refused row changed nothing.
	Rejected map[string]ScannerRejectedRow `json:"rejected"`
	// Device path hint for scanners.yaml (no secrets)
	UserScannersPath string `json:"user_scanners_path,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ScannerListResponse) MarshalJSON() ([]byte, error) {
	type wire ScannerListResponse
	value := wire(v)
	if value.Scanners == nil {
		value.Scanners = []ScannerSummary{}
	}
	if value.Rejected == nil {
		value.Rejected = map[string]ScannerRejectedRow{}
	}
	return literaljson.Marshal(value)
}

// ScannerRejectedRow
type ScannerRejectedRow struct {
	// The scanner id the row named. Absent when the row omitted one.
	ID string `json:"id,omitempty"`
	// Why the row was refused, from the closed set shared with detection packs. Clients branch on this rather than on detail.
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
}

// ScannerSummary
type ScannerSummary struct {
	ID string `json:"id"`
	// library | bundled | external
	Driver     string         `json:"driver"`
	Engine     string         `json:"engine"`
	ScopeKind  string         `json:"scope_kind"`
	Categories []ScanCategory `json:"categories"`
	// True when this scanner currently occupies its category slot.
	Enabled     bool `json:"enabled"`
	CheckOK     bool `json:"check_ok"`
	BinaryFound bool `json:"binary_found,omitempty"`
	// Optional display label for the external binary
	RequiresBinary string   `json:"requires_binary,omitempty"`
	OutputParser   string   `json:"output_parser,omitempty"`
	CatalogSource  string   `json:"catalog_source"`
	Issues         []string `json:"issues,omitempty"`
	// Argv joined without expanding secrets; never env values
	CommandSummary string            `json:"command_summary,omitempty"`
	Label          string            `json:"label,omitempty"`
	Description    string            `json:"description,omitempty"`
	MapperID       string            `json:"mapper_id,omitempty"`
	Runtime        ScanRuntimePolicy `json:"runtime"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ScannerSummary) MarshalJSON() ([]byte, error) {
	type wire ScannerSummary
	value := wire(v)
	if value.Categories == nil {
		value.Categories = []ScanCategory{}
	}
	return literaljson.Marshal(value)
}

// ScopeComparisonSource
type ScopeComparisonSource struct {
	Kind                     string `json:"kind"`
	FileID                   string `json:"file_id"`
	Baseline                 string `json:"baseline"`
	MarkUserEdits            *bool  `json:"mark_user_edits,omitempty"`
	PresentationAfterOrdinal *int64 `json:"presentation_after_ordinal,omitempty"`
}

// SearchExportRequest Carries the same match flags as SearchRequest so an export reproduces exactly what the search view showed.
type SearchExportRequest struct {
	Query           string             `json:"query"`
	OriginProjectID string             `json:"origin_project_id,omitempty"`
	Format          SearchExportFormat `json:"format"`
	// Walk dependency, build and nested checkout directories on demand for this request. Omitted means false.
	IncludeDependencies bool     `json:"include_dependencies,omitempty"`
	Regex               bool     `json:"regex,omitempty"`
	CaseSensitive       bool     `json:"case_sensitive,omitempty"`
	WholeWord           bool     `json:"whole_word,omitempty"`
	Include             []string `json:"include,omitempty"`
	Exclude             []string `json:"exclude,omitempty"`
}

// SearchFacet
type SearchFacet struct {
	Key    string             `json:"key"`
	Values []SearchFacetValue `json:"values"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SearchFacet) MarshalJSON() ([]byte, error) {
	type wire SearchFacet
	value := wire(v)
	if value.Values == nil {
		value.Values = []SearchFacetValue{}
	}
	return literaljson.Marshal(value)
}

// SearchFacetValue
type SearchFacetValue struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

// SearchHistogramBucket
type SearchHistogramBucket struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}

// SearchHit
type SearchHit struct {
	// Stable identity for the same indexed row or source coordinate across pages and refreshed generations.
	HitID           string        `json:"hit_id"`
	HitKind         SearchHitKind `json:"hit_kind"`
	Source          string        `json:"source"`
	Score           float64       `json:"score,omitempty"`
	SessionID       string        `json:"session_id,omitempty"`
	SourceRef       string        `json:"source_ref,omitempty"`
	LegID           string        `json:"leg_id,omitempty"`
	Handle          string        `json:"handle,omitempty"`
	ParentSessionID string        `json:"parent_session_id,omitempty"`
	WorkerID        string        `json:"worker_id,omitempty"`
	ProjectID       string        `json:"project_id"`
	// Attached root for live file and code hits, when known.
	RootID      string `json:"root_id,omitempty"`
	ProjectName string `json:"project_name,omitempty"`
	Snippet     string `json:"snippet,omitempty"`
	// Scannable host-projected label.
	Title string `json:"title"`
	// Host-projected location or source context.
	Context string `json:"context,omitempty"`
	// Repo-relative file path for file-anchored hits.
	Path string `json:"path,omitempty"`
	// 1-based line within path, when known.
	Line int `json:"line,omitempty"`
	// External URL for web hits.
	URL        string           `json:"url,omitempty"`
	Trust      string           `json:"trust,omitempty"`
	Verified   *bool            `json:"verified,omitempty"`
	HintCode   string           `json:"hint_code,omitempty"`
	SymbolKind SourceSymbolKind `json:"symbol_kind,omitempty"`
	// Code point ranges of `title` the query matched; symbol hits carry them.
	TitleHighlights []SourceSearchHighlight `json:"title_highlights,omitempty"`
	// When the hit's source was recorded; omitted when the source has no timestamp.
	CreatedAt *time.Time `json:"created_at,omitempty"`
}

// SearchInterpretation
type SearchInterpretation struct {
	Scope    SearchScopeMode           `json:"scope"`
	Slug     string                    `json:"slug,omitempty"`
	FTSTerms []string                  `json:"fts_terms,omitempty"`
	Filters  []SearchInterpretedFilter `json:"filters,omitempty"`
	// The content scan skipped dependency and build trees; an explicit path filter or include glob re-admits them.
	DependencyTreesExcluded bool `json:"dependency_trees_excluded,omitempty"`
}

// SearchInterpretedFilter One recognized filter with its polarity preserved
type SearchInterpretedFilter struct {
	Field   string `json:"field"`
	Value   string `json:"value"`
	Negated bool   `json:"negated,omitempty"`
}

// SearchIssue
type SearchIssue struct {
	Executor string            `json:"executor"`
	Reason   SearchIssueReason `json:"reason"`
	Limit    int               `json:"limit,omitempty"`
	// Affected-item count for reasons that carry one (files_skipped, catalog_warming, catalog_incomplete, catalog_bounded, index_warming, symbol_budget, and result_limit from the symbol leg)
	Count int `json:"count,omitempty"`
	// Underlying failure for executor_error; for files_skipped, up to 20 of the skipped files with what is wrong with each
	Message string `json:"message,omitempty"`
}

// SearchQueryInvalidDetails Structured details returned on search_query_invalid (and search_pattern_invalid) 400 responses.
type SearchQueryInvalidDetails struct {
	Reason string               `json:"reason,omitempty"`
	Offset int                  `json:"offset,omitempty"`
	Field  string               `json:"field,omitempty"`
	Kind   SearchParseErrorKind `json:"kind,omitempty"`
}

// SearchReplaceApplyFile
type SearchReplaceApplyFile struct {
	RootID string `json:"root_id"`
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	// 0-based indices into the preview hunk list for this file
	Hunks []int `json:"hunks"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SearchReplaceApplyFile) MarshalJSON() ([]byte, error) {
	type wire SearchReplaceApplyFile
	value := wire(v)
	if value.Hunks == nil {
		value.Hunks = []int{}
	}
	return literaljson.Marshal(value)
}

// SearchReplaceApplyRequest
type SearchReplaceApplyRequest struct {
	// Client-generated idempotency key for the complete multi-file replace command; an exact retry returns the original outcome and conflicting reuse returns 409 idempotency_conflict
	OperationID     string                   `json:"operation_id"`
	Query           string                   `json:"query"`
	Replacement     string                   `json:"replacement"`
	OriginProjectID string                   `json:"origin_project_id"`
	Regex           bool                     `json:"regex,omitempty"`
	CaseSensitive   bool                     `json:"case_sensitive,omitempty"`
	WholeWord       bool                     `json:"whole_word,omitempty"`
	Include         []string                 `json:"include,omitempty"`
	Exclude         []string                 `json:"exclude,omitempty"`
	Files           []SearchReplaceApplyFile `json:"files"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SearchReplaceApplyRequest) MarshalJSON() ([]byte, error) {
	type wire SearchReplaceApplyRequest
	value := wire(v)
	if value.Files == nil {
		value.Files = []SearchReplaceApplyFile{}
	}
	return literaljson.Marshal(value)
}

// SearchReplaceApplyResponse
type SearchReplaceApplyResponse struct {
	Files []SearchReplaceFileOutcome `json:"files"`
	// Source-ledger batch shared by every applied file; used for one-click revert
	BatchID string `json:"batch_id"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SearchReplaceApplyResponse) MarshalJSON() ([]byte, error) {
	type wire SearchReplaceApplyResponse
	value := wire(v)
	if value.Files == nil {
		value.Files = []SearchReplaceFileOutcome{}
	}
	return literaljson.Marshal(value)
}

// SearchReplaceFileOutcome
type SearchReplaceFileOutcome struct {
	RootID  string                  `json:"root_id"`
	Path    string                  `json:"path"`
	Applied bool                    `json:"applied"`
	Skipped bool                    `json:"skipped"`
	Reason  SearchReplaceSkipReason `json:"reason,omitempty"`
	Matches int                     `json:"matches,omitempty"`
}

// SearchReplaceFilePreview
type SearchReplaceFilePreview struct {
	RootID string              `json:"root_id"`
	Path   string              `json:"path"`
	SHA256 string              `json:"sha256"`
	Hunks  []SearchReplaceHunk `json:"hunks"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SearchReplaceFilePreview) MarshalJSON() ([]byte, error) {
	type wire SearchReplaceFilePreview
	value := wire(v)
	if value.Hunks == nil {
		value.Hunks = []SearchReplaceHunk{}
	}
	return literaljson.Marshal(value)
}

// SearchReplaceHunk
type SearchReplaceHunk struct {
	// 1-based first line of the matched span
	Line int `json:"line"`
	// 1-based last line of the matched span (equals line for single-line matches)
	EndLine int `json:"end_line"`
	// Full text of the spanned lines before the replacement
	Before string `json:"before"`
	// Full text of the spanned lines after the replacement
	After   string                   `json:"after"`
	Context SearchReplaceHunkContext `json:"context"`
}

// SearchReplacePreviewRequest
type SearchReplacePreviewRequest struct {
	Query           string `json:"query"`
	Replacement     string `json:"replacement"`
	OriginProjectID string `json:"origin_project_id,omitempty"`
	// Walk dependency, build and nested checkout directories on demand for this preview. Omitted means false.
	IncludeDependencies bool     `json:"include_dependencies,omitempty"`
	Regex               bool     `json:"regex,omitempty"`
	CaseSensitive       bool     `json:"case_sensitive,omitempty"`
	WholeWord           bool     `json:"whole_word,omitempty"`
	Include             []string `json:"include,omitempty"`
	Exclude             []string `json:"exclude,omitempty"`
}

// SearchReplacePreviewResponse
type SearchReplacePreviewResponse struct {
	State SearchReplacePreviewState  `json:"state"`
	Files []SearchReplaceFilePreview `json:"files"`
	// A file or hunk limit bounded the preview.
	Truncated bool          `json:"truncated"`
	Issues    []SearchIssue `json:"issues"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SearchReplacePreviewResponse) MarshalJSON() ([]byte, error) {
	type wire SearchReplacePreviewResponse
	value := wire(v)
	if value.Files == nil {
		value.Files = []SearchReplaceFilePreview{}
	}
	if value.Issues == nil {
		value.Issues = []SearchIssue{}
	}
	return literaljson.Marshal(value)
}

// SearchRequest
type SearchRequest struct {
	Query           string       `json:"query"`
	OriginProjectID string       `json:"origin_project_id,omitempty"`
	Cursor          string       `json:"cursor,omitempty"`
	Limit           int          `json:"limit,omitempty"`
	Budget          SearchBudget `json:"budget,omitempty"`
	// Walk dependency, build and nested checkout directories on demand for this request. Omitted means false.
	IncludeDependencies bool `json:"include_dependencies,omitempty"`
	// When true, treat the code pattern as a Go regexp
	Regex         bool `json:"regex,omitempty"`
	CaseSensitive bool `json:"case_sensitive,omitempty"`
	WholeWord     bool `json:"whole_word,omitempty"`
	// Root-relative globs that must match (`**/*.go`)
	Include []string `json:"include,omitempty"`
	// Root-relative globs that exclude a path (wins over include)
	Exclude []string `json:"exclude,omitempty"`
}

// SearchResponse
type SearchResponse struct {
	Hits   []SearchHit        `json:"hits"`
	Status SearchResultStatus `json:"status"`
	// True only when every executor completed without a limit or error.
	Exhaustive bool `json:"exhaustive"`
	// Hits available in this generation before transport paging.
	TotalHits     int                 `json:"total_hits"`
	CountRelation SearchCountRelation `json:"count_relation"`
	// False when facets describe a limited or partial generation.
	FacetsExhaustive bool                    `json:"facets_exhaustive"`
	Facets           []SearchFacet           `json:"facets,omitempty"`
	Histogram        []SearchHistogramBucket `json:"histogram,omitempty"`
	NextCursor       string                  `json:"next_cursor,omitempty"`
	Interpreted      SearchInterpretation    `json:"interpreted,omitempty"`
	Issues           []SearchIssue           `json:"issues,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SearchResponse) MarshalJSON() ([]byte, error) {
	type wire SearchResponse
	value := wire(v)
	if value.Hits == nil {
		value.Hits = []SearchHit{}
	}
	return literaljson.Marshal(value)
}

// SecretIgnoreCandidate
type SecretIgnoreCandidate struct {
	Value string `json:"value"`
}

// SecretIgnoreEntry
type SecretIgnoreEntry struct {
	ID        string `json:"id"`
	Value     string `json:"value"`
	Reason    string `json:"reason"`
	ExpiresOn string `json:"expires_on,omitempty"`
}

// SecretIgnoreList
type SecretIgnoreList struct {
	Rules []SecretIgnoreRule `json:"rules"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SecretIgnoreList) MarshalJSON() ([]byte, error) {
	type wire SecretIgnoreList
	value := wire(v)
	if value.Rules == nil {
		value.Rules = []SecretIgnoreRule{}
	}
	return literaljson.Marshal(value)
}

// SecretIgnoreRule
type SecretIgnoreRule struct {
	ID        string             `json:"id"`
	Value     string             `json:"value"`
	Reason    string             `json:"reason"`
	ExpiresOn string             `json:"expires_on,omitempty"`
	RootID    string             `json:"root_id"`
	Path      string             `json:"path"`
	Status    SecretIgnoreStatus `json:"status"`
}

// SecretInputMeta
type SecretInputMeta struct {
	Name    string `json:"name"`
	Purpose string `json:"purpose,omitempty"`
	// Chat scope lets only this chat and its workers use the reference; project scope lets later chats use it too.
	Scope ManagedSecretScope `json:"scope"`
	// Optional lifetime before the agent can no longer substitute the capability. Authenticated human reveal remains available for recovery, and this does not alter an external credential.
	AgentUseTTLMs int64 `json:"agent_use_ttl_ms,omitempty"`
}

// SecretMarkPreview What marking a range would capture. The host decides eligibility so the client never has to guess what will be refused after a person has already named the capability.
type SecretMarkPreview struct {
	Eligible bool `json:"eligible"`
	// Present only when eligible is false. too_short is the mint floor, set at the shortest length a real credential takes so a PIN is accepted: only one-to-three character selections are refused, because those occur constantly in ordinary text and an exact match would redact unrelated prose rather than protect anything. already_protected means the selection holds bytes a managed secret in this project already protects; a second capability would duplicate that secret rather than protect anything new.
	Reason     string `json:"reason,omitempty"`
	Start      int    `json:"start"`
	End        int    `json:"end"`
	RuneLength int    `json:"rune_length"`
	ByteLength int    `json:"byte_length"`
	// Synthetic character classes and run lengths for the captured bytes.
	Shape           string `json:"shape,omitempty"`
	TrimmedLeading  int    `json:"trimmed_leading,omitempty"`
	TrimmedTrailing int    `json:"trimmed_trailing,omitempty"`
}

// SecretMarkRange A rune range in one editor document. The client sends offsets, never bytes: the host slices the value from its own copy of the draft, so a credential never travels in a request body, an access log, or an error path.
type SecretMarkRange struct {
	// Document revision the range was selected against. A mismatch is refused.
	Revision int64 `json:"revision"`
	Start    int   `json:"start"`
	End      int   `json:"end"`
	// Strip surrounding whitespace and one matched quote layer before capturing. Omitted means trim: the quote around a credential is syntax in the file, not part of the value that travels.
	Trim *bool `json:"trim,omitempty"`
}

// SecretMarkRequest Mint a project-scoped managed secret from bytes already present in a project file.
type SecretMarkRequest struct {
	Range   SecretMarkRange `json:"range"`
	Name    string          `json:"name"`
	Purpose string          `json:"purpose"`
	// Idempotency key. Repeating a mark with the same key returns the same capability.
	OperationID string `json:"operation_id,omitempty"`
}

// SecretScreen Provenance for one completed text screen. Presence means screening ran; absence means screening was unavailable. An empty span list does not say the text is free of credentials — no pattern catalog recognizes every one. Spans use rune offsets into the exact text carried beside this screen.
type SecretScreen struct {
	// Whether the screen covered only a prefix of the document.
	Truncated bool `json:"truncated"`
	// Bytes actually screened.
	ScreenedBytes int `json:"screened_bytes,omitempty"`
	// Editor-document revision the spans were computed against. Omitted for immutable comparison content.
	ScreenedRevision int64 `json:"screened_revision,omitempty"`
	// Vendored detection catalog the screen ran against. Empty when no vendor catalog is loaded.
	CatalogVersion string       `json:"catalog_version,omitempty"`
	Spans          []SecretSpan `json:"spans,omitempty"`
}

// SecretSpan One screened range in an editor document. Offsets are rune positions into the document draft, matching the redaction-span convention. A span never carries the matched bytes; clients render from this list rather than by searching content, and must not infer a span from text.
type SecretSpan struct {
	// Rune offset of the first matched character in the draft.
	Start int `json:"start"`
	// Rune offset one past the last matched character.
	End   int             `json:"end"`
	State SecretSpanState `json:"state"`
	// Catalog rule identity, or the managed-capability evidence id.
	RuleID string `json:"rule_id"`
	// Human-readable rule name for presentation.
	RuleTitle string `json:"rule_title,omitempty"`
	// Managed capability token. Present only when state is `tracked`. A project screen carries it for every live capability, whichever chat created it; a jar entry has none.
	Reference string `json:"reference,omitempty"`
	// Synthetic character classes and run lengths — a receipt for which bytes matched, never the bytes.
	Shape string `json:"shape,omitempty"`
}

// SecurityBaseline The generation automatic scanning measures change against.
type SecurityBaseline struct {
	SnapshotID string    `json:"snapshot_id"`
	CreatedAt  time.Time `json:"created_at"`
	FileCount  int       `json:"file_count"`
	// Folders and files this generation could not observe.
	UnobservedPaths int `json:"unobserved_paths"`
}

// SecurityFinding
type SecurityFinding struct {
	RuleID       string                      `json:"rule_id"`
	Level        FindingLevel                `json:"level"`
	Message      string                      `json:"message"`
	Locations    []SecurityFindingLocation   `json:"locations"`
	Dataflow     *SecurityFindingDataflow    `json:"dataflow,omitempty"`
	Fingerprints SecurityFindingFingerprints `json:"fingerprints"`
	Tool         ToolDescriptor              `json:"tool"`
	Properties   *SecurityFindingProperties  `json:"properties,omitempty"`
	History      *SecurityFindingHistory     `json:"history,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SecurityFinding) MarshalJSON() ([]byte, error) {
	type wire SecurityFinding
	value := wire(v)
	if value.Locations == nil {
		value.Locations = []SecurityFindingLocation{}
	}
	return literaljson.Marshal(value)
}

// SecurityFindingCallTrace
type SecurityFindingCallTrace struct {
	Location      SecurityFindingLocation   `json:"location"`
	Intermediates []SecurityFindingLocation `json:"intermediates,omitempty"`
	Callee        *SecurityFindingCallTrace `json:"callee,omitempty"`
}

// SecurityFindingDataflow Engine-reported flow evidence. Presence does not establish path feasibility or exploitability.
type SecurityFindingDataflow struct {
	Source        *SecurityFindingCallTrace `json:"source,omitempty"`
	Intermediates []SecurityFindingLocation `json:"intermediates,omitempty"`
	Sink          *SecurityFindingCallTrace `json:"sink,omitempty"`
}

// SecurityFindingFingerprints
type SecurityFindingFingerprints struct {
	Primary string `json:"primary"`
}

// SecurityFindingHistory The generation that first showed this finding to its scanner series. A full pass that re-observes a known finding keeps the history its first observation gave it.
type SecurityFindingHistory struct {
	IntroducedAt         time.Time `json:"introduced_at"`
	IntroducedSnapshotID string    `json:"introduced_snapshot_id,omitempty"`
	IntroducedScanID     string    `json:"introduced_scan_id,omitempty"`
}

// SecurityFindingLocation
type SecurityFindingLocation struct {
	URI         string `json:"uri"`
	StartLine   int    `json:"start_line,omitempty"`
	StartColumn int    `json:"start_column,omitempty"`
	EndLine     int    `json:"end_line,omitempty"`
	EndColumn   int    `json:"end_column,omitempty"`
}

// SecurityFindingLycaonProperties
type SecurityFindingLycaonProperties struct {
	Kind        FindingKind        `json:"kind,omitempty"`
	Categories  []ScanCategory     `json:"categories,omitempty"`
	Advisory    *AdvisoryRef       `json:"advisory,omitempty"`
	HintCode    string             `json:"hint_code,omitempty"`
	Disposition FindingDisposition `json:"disposition,omitempty"`
	Sources     []string           `json:"sources,omitempty"`
}

// SecurityFindingProperties
type SecurityFindingProperties struct {
	Lycaon *SecurityFindingLycaonProperties `json:"lycaon,omitempty"`
}

// SecurityFullPass One requested full pass. Every member reads every admitted file of the same source generation, so members start together once each scanner has finished earlier work. The pass is finished when no member is waiting and every started member's scan is terminal.
type SecurityFullPass struct {
	// The pass id, which is also its security assessment id once it starts.
	AssessmentID string    `json:"assessment_id"`
	RequestedAt  time.Time `json:"requested_at"`
	// When the members were dispatched together; absent while any member waits.
	StartedAt      *time.Time         `json:"started_at,omitempty"`
	CompletedAt    *time.Time         `json:"completed_at,omitempty"`
	CoverageStatus ScanCoverageStatus `json:"coverage_status,omitempty"`
	Trigger        ScanTrigger        `json:"trigger,omitempty"`
	// Set when this folder's scanner selection could not be read at pass admission, so the pass ran with the scanners selected before.
	SelectionUnread string                   `json:"selection_unread_reason,omitempty"`
	Members         []SecurityFullPassMember `json:"members"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SecurityFullPass) MarshalJSON() ([]byte, error) {
	type wire SecurityFullPass
	value := wire(v)
	if value.Members == nil {
		value.Members = []SecurityFullPassMember{}
	}
	return literaljson.Marshal(value)
}

// SecurityFullPassMember One scanner of a full pass and how far it has come.
type SecurityFullPassMember struct {
	ScannerID string              `json:"scanner_id"`
	Phase     FullPassMemberPhase `json:"phase"`
	Scan      *CodeScan           `json:"scan,omitempty"`
}

// SecurityOverview What the Security stage states above its findings: what change is measured against, whether a full pass exists, and what is running now.
type SecurityOverview struct {
	ProjectID string             `json:"project_id"`
	Enabled   bool               `json:"enabled"`
	Coverage  ScanCoverageStatus `json:"coverage_status,omitempty"`
	Baseline  *SecurityBaseline  `json:"baseline,omitempty"`
	LastFull  *SecurityFullPass  `json:"last_full,omitempty"`
	Running   *SecurityFullPass  `json:"running,omitempty"`
	// Set while the project's scanner selection can't be read, with the file and its fault. scanners then holds the last selection that was read, which goes on; none are added or retired.
	SelectionUnread         string                 `json:"selection_unread_reason,omitempty"`
	Scanners                []SecurityScannerState `json:"scanners"`
	IntroducedSinceBaseline int                    `json:"introduced_since_baseline"`
	FixedSinceBaseline      int                    `json:"fixed_since_baseline"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SecurityOverview) MarshalJSON() ([]byte, error) {
	type wire SecurityOverview
	value := wire(v)
	if value.Scanners == nil {
		value.Scanners = []SecurityScannerState{}
	}
	return literaljson.Marshal(value)
}

// SecurityScannerState
type SecurityScannerState struct {
	ID          string         `json:"id"`
	Label       string         `json:"label"`
	Categories  []ScanCategory `json:"categories"`
	Available   bool           `json:"available"`
	Unavailable string         `json:"unavailable_reason,omitempty"`
	LastFullAt  *time.Time     `json:"last_full_at,omitempty"`
	Running     bool           `json:"running"`
	// True once the scanner holds a series for this project, so admitted writes arm it. Automatic scanning is change-driven: an empty delta produces no scan record, so an absence of recent runs under a watching scanner means the tree was quiet, not that scanning lapsed.
	Watching bool `json:"watching"`
	// When this scanner's series last finished a scan of any target.
	LastCompletedAt *time.Time `json:"last_completed_at,omitempty"`
	// True when the execution identity the series last covered is not the one this scanner would run now — a rule or engine change since its results were established. Requires positive evidence of drift: a series that has covered nothing has no pass to invalidate, and an identity that cannot be resolved is never reported as a change.
	PassSuperseded bool `json:"pass_superseded"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SecurityScannerState) MarshalJSON() ([]byte, error) {
	type wire SecurityScannerState
	value := wire(v)
	if value.Categories == nil {
		value.Categories = []ScanCategory{}
	}
	return literaljson.Marshal(value)
}

// SecurityScannersSettingsResponse
type SecurityScannersSettingsResponse struct {
	// Main switch for Security scanners. When false, Context → Security scanners is hidden, project-open and tool/workflow scans do not run, and scan tools reject.
	Enabled    bool     `json:"enabled"`
	MergedFrom []string `json:"merged_from"`
	// Effective landed-change scan scope.
	LandedChangeScope LandedChangeScope `json:"landed_change_scope"`
	// Effective source re-read policy for scan publications.
	SourceVerify SourceVerify `json:"source_verify"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SecurityScannersSettingsResponse) MarshalJSON() ([]byte, error) {
	type wire SecurityScannersSettingsResponse
	value := wire(v)
	if value.MergedFrom == nil {
		value.MergedFrom = []string{}
	}
	return literaljson.Marshal(value)
}

// SelectScannerSlotRequest
type SelectScannerSlotRequest struct {
	// Empty clears the slot
	ScannerID string `json:"scanner_id"`
}

// Session
type Session struct {
	ID string `json:"id"`
	// Display title (auto until the user renames); omitted until set
	Title     string `json:"title,omitempty"`
	ProjectID string `json:"project_id"`
	// Person who started the session. Child sessions share their parent's owner. Read-only; ignored on input.
	OwnerPersonID string `json:"owner_person_id"`
	// Active root for this session; omitted when no roots
	WorkspaceRootID string `json:"workspace_root_id,omitempty"`
	// Computed on read from workspace_root_id or primary root; omitted when project has no roots
	WorkspacePath string         `json:"workspace_path,omitempty"`
	Posture       SessionPosture `json:"posture"`
	// Effective mode of the root chat.
	Mode SessionMode `json:"mode"`
	// True once the root chat has admitted a prompt or workflow. Rewind preserves this fact.
	Started bool `json:"started"`
	// The root chat that owns the mode and started state.
	RootSessionID string        `json:"root_session_id"`
	AgentType     string        `json:"agent_type,omitempty"`
	ProviderID    string        `json:"provider_id,omitempty"`
	Model         string        `json:"model,omitempty"`
	Status        SessionStatus `json:"status"`
	// How the session's last turn ended. Omitted while a turn runs and when no turn has ended since the session was created or rewound.
	IdleDisposition      SessionIdleDisposition `json:"idle_disposition,omitempty"`
	ParentSessionID      string                 `json:"parent_session_id,omitempty"`
	CompactionGeneration int                    `json:"compaction_generation,omitempty"`
	// Server-derived: true once this session has ingested untrusted external content (web tools, MCP, or web-researcher worker summary). Read-only; ignored on input.
	UntrustedContent bool `json:"untrusted_content,omitempty"`
	// Server-derived 1-based ordinal of the session's newest user turn, and the same number the source ledger stamps on writes made during it. A client addressing a turn (source `baseline=turn:{session_id},{n}`) cites this value rather than counting transcript messages itself; `baseline=turn:{session_id}` lets the host resolve it. 0 means no user turn has started. Read-only; ignored on input.
	CurrentTurn int `json:"current_turn,omitempty"`
	// Server-derived: true while the host holds an admitted human prompt it will run without further human action and whose turn has not begun. That covers a prompt between admission and its turn, a command that ends without a turn while it runs, and next-turn draft items the host will drain, unless the draft is held for editing and the item is not reserved by Send. The gap between one turn's idle boundary and the next turn's busy is therefore never a session at rest. Omitted when false. Read-only; ignored on input.
	PromptPending bool            `json:"prompt_pending,omitempty"`
	UI            *SessionUiState `json:"ui,omitempty"`
	// Set while the session is archived (out of the working set); omitted when active
	ArchivedAt *time.Time `json:"archived_at,omitempty"`
	// Order among the project's pinned chats, lowest first; omitted when unpinned. Archiving the session or moving it to another project unpins it. Read-only; ignored on input.
	PinRank *int `json:"pin_rank,omitempty"`
	// When the person last had this session readable on screen. A turn that completes after this stamp is a result they have not seen, which is what puts the session in the attention view's `finished` class. Omitted until the session has been read. Written by POST /v1/sessions/{id}/seen; ignored on other input.
	SeenAt    *time.Time `json:"seen_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	// When the transcript last gained a visible message, or the creation time before that. Viewing, pinning, renaming, and other record changes leave it alone. Read-only; ignored on input.
	ActivityAt time.Time `json:"activity_at"`
	// Last change to the session record, including lifecycle and read state
	UpdatedAt time.Time `json:"updated_at"`
}

// SessionBackgroundDirectJob
type SessionBackgroundDirectJob struct {
	ProcessID  string                        `json:"process_id"`
	ToolCallID string                        `json:"tool_call_id,omitempty"`
	Status     SessionBackgroundDirectStatus `json:"status"`
}

// SessionBackgroundExecutionJob
type SessionBackgroundExecutionJob struct {
	ProcessID  string                        `json:"process_id"`
	ToolCallID string                        `json:"tool_call_id,omitempty"`
	Capability string                        `json:"capability"`
	Status     SessionBackgroundDirectStatus `json:"status"`
}

// SessionBootstrap
type SessionBootstrap struct {
	// Replay boundary captured before the snapshot was read
	EventCursor        string               `json:"event_cursor"`
	Session            Session              `json:"session"`
	ContinuationNotice *ContinuationNotice  `json:"continuation_notice,omitempty"`
	Continuations      []ActionContinuation `json:"continuations,omitempty"`
	// Current host work leases for this session. Omitted when no leases remain.
	Activities []ActivityEvent `json:"activities,omitempty"`
	// Current active logical model call for this session, including wait phase and host timestamps. Omitted when no model call is active.
	ActiveLLMCall *LLMCallEvent `json:"active_llm_call,omitempty"`
	// Authoritative host LLM call sequence at snapshot capture, carried even when active_llm_call is absent so clients can reject stale empty snapshots and delayed pre-snapshot events.
	ActiveLLMCallSeq int64 `json:"active_llm_call_seq,omitempty"`
	// Opaque host publisher instance identifier scoping active_llm_call_seq across host restarts.
	ActiveLLMCallEpoch string                    `json:"active_llm_call_epoch,omitempty"`
	Transcript         SessionTranscriptPage     `json:"transcript"`
	Progress           ProgressDigest            `json:"progress"`
	TurnClock          TurnClock                 `json:"turn_clock"`
	Findings           FindingsDigest            `json:"findings"`
	Queue              QueueDraft                `json:"queue"`
	Coordinator        CoordinatorRunContext     `json:"coordinator"`
	Workers            []WorkerTask              `json:"workers"`
	Checkpoints        []CheckpointEvent         `json:"checkpoints"`
	BackgroundOutputs  []BackgroundProcessOutput `json:"background_outputs"`
	Previews           []PreviewAttachment       `json:"previews"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SessionBootstrap) MarshalJSON() ([]byte, error) {
	type wire SessionBootstrap
	value := wire(v)
	if value.Workers == nil {
		value.Workers = []WorkerTask{}
	}
	if value.Checkpoints == nil {
		value.Checkpoints = []CheckpointEvent{}
	}
	if value.BackgroundOutputs == nil {
		value.BackgroundOutputs = []BackgroundProcessOutput{}
	}
	if value.Previews == nil {
		value.Previews = []PreviewAttachment{}
	}
	return literaljson.Marshal(value)
}

// SessionCompactResponse
type SessionCompactResponse struct {
	Generation      int `json:"generation"`
	TokensBefore    int `json:"tokens_before"`
	TokensAfter     int `json:"tokens_after"`
	ChunksCompacted int `json:"chunks_compacted"`
	// Whether a conversation summary was published.
	SessionCompacted bool `json:"session_compacted"`
	// Target in the host transcript estimate units.
	TargetTokens int `json:"target_tokens"`
	// Whether the resulting transcript estimate fits the target.
	TargetMet bool `json:"target_met"`
	// Compaction outcome or reason no session summary was accepted.
	Reason string `json:"reason"`
	// An unchanged unproductive summary attempt was reused without a provider call.
	CacheHit bool `json:"cache_hit"`
	// Ordinary text encoding or estimated; excludes provider framing and media tokens.
	MeasurementMethod string `json:"measurement_method"`
	// Projected text units before compaction, including trust markers and tool arguments.
	TextTokensBefore int `json:"text_tokens_before"`
	// Projected text units after compaction, using the same measurement method.
	TextTokensAfter int `json:"text_tokens_after"`
}

// SessionContextResponse
type SessionContextResponse struct {
	EstimatedTokens      int `json:"estimated_tokens"`
	BudgetRemaining      int `json:"budget_remaining"`
	CompactionGeneration int `json:"compaction_generation"`
	OversizedChunks      int `json:"oversized_chunks"`
}

// SessionEvent
type SessionEvent struct {
	ID string `json:"id"`
	// Associated project; explicit so device-wide subscriptions never infer scope.
	ProjectID string             `json:"project_id"`
	Action    SessionEventAction `json:"action"`
	// Display title (auto until the user renames); omitted until set
	Title       string        `json:"title,omitempty"`
	Status      SessionStatus `json:"status"`
	LastMessage string        `json:"last_message,omitempty"`
	// Server-derived session untrusted-content fact (same semantics as Session.untrusted_content).
	UntrustedContent bool `json:"untrusted_content,omitempty"`
	// Session.current_turn, carried on the event so a client reading a chat's current turn (`baseline=turn:{session_id}`) knows to read it again when a new turn starts, without refetching the session.
	CurrentTurn     int                    `json:"current_turn,omitempty"`
	UI              *SessionUiState        `json:"ui,omitempty"`
	HostError       *SessionHostError      `json:"host_error,omitempty"`
	IdleDisposition SessionIdleDisposition `json:"idle_disposition,omitempty"`
	// Session.prompt_pending as of this event, omitted when false. Every session event states it, so a client applying the newest event by revision never shows a session at rest while an admitted prompt waits to start.
	PromptPending bool        `json:"prompt_pending,omitempty"`
	Mode          SessionMode `json:"mode,omitempty"`
	// Root chat started state. Omitted when the event carries no update.
	Started *bool `json:"started,omitempty"`
}

// SessionHostError
type SessionHostError struct {
	Code            NoticeCode     `json:"code,omitempty"`
	Title           string         `json:"title,omitempty"`
	Message         string         `json:"message,omitempty"`
	SuggestedAction string         `json:"suggested_action,omitempty"`
	Actions         []NoticeAction `json:"actions,omitempty"`
	// Host-declared tier. Always `non_catastrophic` here: a condition that blocks the app cannot be delivered on a session event, because that needs a session the user cannot reach.
	Tier NoticeTier `json:"tier,omitempty"`
	// Host-declared scope. Usually `session` — the enclosing event's `id` names which one — but a condition wider than the chat that raised it (an unconfigured provider, say) is declared at its true scope so it renders once rather than in every chat.
	Scope NoticeScope `json:"scope,omitempty"`
	// Which declared resolution produced `tier`/`scope`.
	Resolution string `json:"resolution,omitempty"`
}

// SessionListPage One seek page of a project's chats plus the total under the same filter
type SessionListPage struct {
	Sessions []SessionSummary `json:"sessions"`
	Total    int              `json:"total"`
	// Opaque cursor for the next page; omitted on the last page
	NextCursor string `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SessionListPage) MarshalJSON() ([]byte, error) {
	type wire SessionListPage
	value := wire(v)
	if value.Sessions == nil {
		value.Sessions = []SessionSummary{}
	}
	return literaljson.Marshal(value)
}

// SessionProtectionState Persistent app/session protection chrome. Mediation unavailable and full sandbox bypass are distinct — never one ambiguous uncontained banner.
type SessionProtectionState struct {
	// A startup override removes the app configuration read floor. Protected key material remains subject to its independent rules.
	ControlPlaneReadsAllowed bool `json:"control_plane_reads_allowed,omitempty"`
	// Resolved folders added to default write access by a startup override. Protected paths within these folders remain restricted.
	AdditionalWriteRoots []string `json:"additional_write_roots,omitempty"`
	// Network mediation cannot start. Outbound connections are blocked; commands that do not use the network are unaffected.
	MediationUnavailable bool `json:"mediation_unavailable,omitempty"`
	// Sandbox protections are turned off. Commands may access the machine and network without mediation.
	SandboxBypass bool `json:"sandbox_bypass,omitempty"`
	// Active or reconstructed background direct-IP processes.
	BackgroundDirect []SessionBackgroundDirectJob `json:"background_direct,omitempty"`
	// Processes with approved process control or host execution that have not been observed exiting.
	BackgroundExecution []SessionBackgroundExecutionJob `json:"background_execution,omitempty"`
}

// SessionStandingWatchOrigin
type SessionStandingWatchOrigin struct {
	WatchID   string `json:"watch_id"`
	WatchName string `json:"watch_name"`
	RunID     string `json:"run_id"`
	Deleted   bool   `json:"deleted"`
}

// SessionSummary Metadata-only chat list row; worker child sessions are never listed
type SessionSummary struct {
	// Effective mode of the root chat.
	Mode SessionMode `json:"mode"`
	// True once the root chat has admitted a prompt or workflow. Rewind preserves this fact.
	Started   bool   `json:"started"`
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	// Person who started the session.
	OwnerPersonID string         `json:"owner_person_id"`
	Title         string         `json:"title,omitempty"`
	Posture       SessionPosture `json:"posture"`
	Status        SessionStatus  `json:"status"`
	ArchivedAt    *time.Time     `json:"archived_at,omitempty"`
	// Order among the project's pinned chats, lowest first; omitted when unpinned
	PinRank      *int `json:"pin_rank,omitempty"`
	MessageCount int  `json:"message_count"`
	// Count of live background commands (JobModeBackground) attributed to this session; omitted when 0.
	BackgroundRunning int       `json:"background_running,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	// When the transcript last gained a visible message, or the creation time before that
	ActivityAt time.Time `json:"activity_at"`
}

// SessionTranscriptPage
type SessionTranscriptPage struct {
	// One contiguous Ord window in ascending order (default = newest page / live tail)
	Messages []Message `json:"messages"`
	// Durable clocks of the visible user turns opened by messages in this page, keyed by opening message id. Worker transcript pages carry none.
	TurnClocks map[string]TurnClock `json:"turn_clocks"`
	// Decision-engine receipts of the turns opened by messages in this page, keyed by opening message id, each list in recorded order.
	TurnLoads map[string][]TurnLoad `json:"turn_loads"`
	// Transcript mutation clock at read time, taken in the same transaction as the rows; Den installs the page as a baseline and keeps rows whose seq exceeds it
	Watermark int64 `json:"watermark"`
	// Opaque pagination cursor to fetch the previous (older) window of messages. Omitted when no older messages exist.
	BeforeCursor string `json:"before_cursor,omitempty"`
	// Opaque pagination cursor to fetch the next (newer) window of messages. Omitted when no newer messages exist.
	AfterCursor string `json:"after_cursor,omitempty"`
	// Ord span of the whole transcript this window belongs to (the chat, or one worker run when worker_id was given), read in the same transaction as the rows. Den sizes unloaded history from it so the scroll range covers the whole conversation before every page is resident. Omitted while the transcript has no rows.
	OrdBounds *TranscriptOrdBounds `json:"ord_bounds,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SessionTranscriptPage) MarshalJSON() ([]byte, error) {
	type wire SessionTranscriptPage
	value := wire(v)
	if value.Messages == nil {
		value.Messages = []Message{}
	}
	if value.TurnClocks == nil {
		value.TurnClocks = map[string]TurnClock{}
	}
	if value.TurnLoads == nil {
		value.TurnLoads = map[string][]TurnLoad{}
	}
	return literaljson.Marshal(value)
}

// SessionUiState
type SessionUiState struct {
	PendingWorkflowStart *PendingWorkflowStart       `json:"pending_workflow_start,omitempty"`
	Protection           *SessionProtectionState     `json:"protection,omitempty"`
	StandingWatch        *SessionStandingWatchOrigin `json:"standing_watch,omitempty"`
}

// SetProviderCredentialRequest
type SetProviderCredentialRequest struct {
	APIKey string `json:"api_key"`
}

// SettingsEvent
type SettingsEvent struct {
	Area   SettingsArea  `json:"area"`
	Scope  SettingsScope `json:"scope"`
	Action string        `json:"action"`
}

// SettingsLimitsPatch Merge selected limits. Omitted fields remain unchanged; null restores the global value for project scope or the built-in default for global scope. At project scope only the spend guardrail fields apply: session_spend_ceiling_nano_usd, spend_ceiling_enabled, spend_warning_ratio and spend_soft_stop. Every other field is a device setting, and a project-scope patch that names one is refused with project_limits_device_only without saving anything. A project can only tighten the device's spend guardrail: a higher or disabled ceiling, or a soft landing the device turned off, is refused with project_spend_looser; any other spend change the project could not hold without its ceiling on is refused with project_spend_ceiling_required. A ceiling equal to the device's leaves the project without its own.
type SettingsLimitsPatch struct {
	// Tool-loop iteration cap per prompt turn.
	MaxIterations *int `json:"max_iterations,omitempty"`
	// Iteration cap for coordinator overlay promote surface.
	OverlayPromoteMaxIterations *int `json:"overlay_promote_max_iterations,omitempty"`
	// Tool results larger than this are truncated before LLM history append. 0 uses the derived ceiling. A larger value is saved, but the ceiling still applies.
	MaxToolResultBytes *int `json:"max_tool_result_bytes,omitempty"`
	// When true (default), host may auto-prompt coordinator after worker legs.
	CoordinatorLoop *bool `json:"coordinator_loop,omitempty"`
	// Per workflow run cap on coordinator loop wake cycles. 0 uses the value derived from the coordinator model's context window.
	MaxCoordinatorLoopCycles *int `json:"max_coordinator_loop_cycles,omitempty"`
	// Wall-clock cap (milliseconds) for one LLM stream completion, in whole seconds.
	LLMTurnTimeoutMs *int `json:"llm_turn_timeout_ms,omitempty"`
	// Wall-clock cap (milliseconds) for one host-initiated coordinator prompt turn, in whole seconds.
	CoordinatorHostTurnTimeoutMs *int `json:"coordinator_host_turn_timeout_ms,omitempty"`
	// Longest time one sleep or wait may stay parked, in milliseconds (whole seconds).
	CoordinatorMaxSleepMs *int `json:"coordinator_max_sleep_ms,omitempty"`
	// Wall-clock cap (milliseconds) blocking until parent-session workers finish, in whole seconds.
	AwaitParentWorkersTimeoutMs *int `json:"await_parent_workers_timeout_ms,omitempty"`
	// Opt-in per-session nano-USD spend limit (enforced only when spend_ceiling_enabled is true and spend is priced).
	SessionSpendCeilingNanoUSD *int64 `json:"session_spend_ceiling_nano_usd,omitempty"`
	// Share of the session spend limit at which the host emits a one-shot warning.
	SpendWarningRatio *float64 `json:"spend_warning_ratio,omitempty"`
	// When true and session_spend_ceiling_nano_usd is greater than zero, land and pause the loop once estimated session spend reaches the ceiling.
	SpendCeilingEnabled *bool `json:"spend_ceiling_enabled,omitempty"`
	// When true (default), a coordinator that crosses the ceiling while already running receives one final tool-capable wind-down round. A response without tool calls is final; after tool calls, the host requests one prose-only closeout. New prompts and worker sessions remain blocked at the ceiling.
	SpendSoftStop *bool `json:"spend_soft_stop,omitempty"`
}

// SettingsLimitsResponse Limits in effect for the scope. GET and PATCH both return effective values: the saved preferences under the ceilings derived from the coordinator model's context window and live budget under the scope's model policy. These are the values a session on that scope without a pinned model runs under. The saved preferences themselves are kept unchanged.
type SettingsLimitsResponse struct {
	Scope SettingsScope `json:"scope"`
	// Tool-loop iteration cap per prompt turn.
	MaxIterations int `json:"max_iterations"`
	// Iteration cap for coordinator overlay promote surface.
	OverlayPromoteMaxIterations int `json:"overlay_promote_max_iterations"`
	// Effective size above which tool results are truncated before LLM history append. The saved preference capped at the scope's derived ceiling; the ceiling itself when the preference is 0 or unset.
	MaxToolResultBytes int `json:"max_tool_result_bytes"`
	// When true (default), host may auto-prompt coordinator after worker legs.
	CoordinatorLoop *bool `json:"coordinator_loop,omitempty"`
	// Effective per workflow run cap on coordinator loop wake cycles. The saved preference, or the value derived for the scope when the preference is 0 or unset.
	MaxCoordinatorLoopCycles int `json:"max_coordinator_loop_cycles,omitempty"`
	// Wall-clock cap (milliseconds) for one LLM stream completion, in whole seconds.
	LLMTurnTimeoutMs int `json:"llm_turn_timeout_ms"`
	// Wall-clock cap (milliseconds) for one host-initiated coordinator prompt turn, in whole seconds.
	CoordinatorHostTurnTimeoutMs int `json:"coordinator_host_turn_timeout_ms"`
	// Longest time one sleep or wait may stay parked, in milliseconds (whole seconds).
	CoordinatorMaxSleepMs int `json:"coordinator_max_sleep_ms"`
	// Wall-clock cap (milliseconds) blocking until parent-session workers finish, in whole seconds.
	AwaitParentWorkersTimeoutMs int `json:"await_parent_workers_timeout_ms"`
	// Opt-in per-session nano-USD spend limit (enforced only when spend_ceiling_enabled is true and spend is priced).
	SessionSpendCeilingNanoUSD int64 `json:"session_spend_ceiling_nano_usd,omitempty"`
	// Share of the session spend limit at which the host emits a one-shot warning.
	SpendWarningRatio float64 `json:"spend_warning_ratio,omitempty"`
	// When true and session_spend_ceiling_nano_usd is greater than zero, land and pause the loop once estimated session spend reaches the ceiling.
	SpendCeilingEnabled bool `json:"spend_ceiling_enabled,omitempty"`
	// When true, a coordinator that crosses the ceiling while already running receives one final tool-capable wind-down round. A response without tool calls is final; after tool calls, the host requests one prose-only closeout. New prompts and worker sessions remain blocked at the ceiling.
	SpendSoftStop bool     `json:"spend_soft_stop"`
	MergedFrom    []string `json:"merged_from"`
	// Present on project scope when the project's limits.yaml was not fully applied: an unreadable file, so the limits shown are the device's, or device-only keys, which are ignored while the file's spend guardrail applies. The project's limits cannot be saved until the file is fixed.
	Rejected []ProjectSettingsRejectedRow `json:"rejected,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SettingsLimitsResponse) MarshalJSON() ([]byte, error) {
	type wire SettingsLimitsResponse
	value := wire(v)
	if value.MergedFrom == nil {
		value.MergedFrom = []string{}
	}
	return literaljson.Marshal(value)
}

// SettingsPricing
type SettingsPricing struct {
	CostTrackingEnabled bool `json:"cost_tracking_enabled,omitempty"`
	// Present when tracking is on; stamped on off→on.
	CostTrackingSinceAt *time.Time `json:"cost_tracking_since_at,omitempty"`
	// Feed rows with at most one selected (`enabled: true`); tracking on requires exactly one.
	Sources []SettingsPricingSource `json:"sources,omitempty"`
}

// SettingsPricingResponse
type SettingsPricingResponse struct {
	CostTrackingEnabled bool `json:"cost_tracking_enabled"`
	// Present when tracking is on; stamped on off→on.
	CostTrackingSinceAt *time.Time `json:"cost_tracking_since_at,omitempty"`
	// Catalog feed rows with at most one selected (`enabled: true`); tracking on requires exactly one.
	Sources          []SettingsPricingSource `json:"sources"`
	AvailableSources []PricingSourceMeta     `json:"available_sources"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SettingsPricingResponse) MarshalJSON() ([]byte, error) {
	type wire SettingsPricingResponse
	value := wire(v)
	if value.Sources == nil {
		value.Sources = []SettingsPricingSource{}
	}
	if value.AvailableSources == nil {
		value.AvailableSources = []PricingSourceMeta{}
	}
	return literaljson.Marshal(value)
}

// SettingsPricingSource
type SettingsPricingSource struct {
	ID string `json:"id"`
	// True for the single selected pricing source.
	Enabled bool `json:"enabled"`
}

// SkillActivation
type SkillActivation struct {
	// Skill id from SKILL.md frontmatter.
	Name string `json:"name"`
	// Full authored description, not the bounded index projection.
	Description string `json:"description,omitempty"`
	// SKILL.md body the activation delivered, without the host's directory and file trailer. Carried so the card renders the skill rather than re-deriving it from the envelope text.
	Instructions string `json:"instructions"`
	// Provenance label for where the skill was read from — an absolute host path for a project or installed skill, a config-relative path for one that ships in the binary. It is a label, not an openable path.
	Dir string `json:"dir,omitempty"`
	// Bundled files listed in the activation, relative to the skill directory.
	Resources []string `json:"resources,omitempty"`
	// Regular resources beyond the listing bound.
	ResourcesOmitted int `json:"resources_omitted,omitempty"`
	// Skill came from the project overlay rather than a host or bundled pack.
	Project       bool   `json:"project,omitempty"`
	PackID        string `json:"pack_id,omitempty"`
	License       string `json:"license,omitempty"`
	Compatibility string `json:"compatibility,omitempty"`
	// Author's allowed-tools frontmatter. Shown so a skill that declares tool limits reads honestly; this host never honors it as a permission.
	AllowedTools string `json:"allowed_tools,omitempty"`
}

// SourceAttributedText Character range in UTF-16 code units after CRLF is normalized to LF. The comparison endpoints retain their original text and saved hashes.
type SourceAttributedText struct {
	Index        uint32              `json:"index"`
	Length       uint32              `json:"length"`
	Contributors []SourceContributor `json:"contributors"`
	// Authored in the selected chat or turn, subject to the marking choice.
	Selected bool `json:"selected"`
	// False when the person's edit is left unmarked.
	Visible bool `json:"visible"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceAttributedText) MarshalJSON() ([]byte, error) {
	type wire SourceAttributedText
	value := wire(v)
	if value.Contributors == nil {
		value.Contributors = []SourceContributor{}
	}
	return literaljson.Marshal(value)
}

// SourceAttributionInterval Inclusive 1-based line span containing text attributed to an agent change. Spans may overlap when several agents contributed to the same line.
type SourceAttributionInterval struct {
	StartLine  int       `json:"start_line"`
	EndLine    int       `json:"end_line"`
	SessionID  *string   `json:"session_id,omitempty"`
	Turn       int       `json:"turn"`
	ToolCallID *string   `json:"tool_call_id,omitempty"`
	RecordedAt time.Time `json:"recorded_at"`
	// The change that wrote this text; its Walk step explains it.
	EffectID *string `json:"effect_id,omitempty"`
}

// SourceAttributionResponse Line provenance for one file. head_sha256 is the tip after hash the
// intervals describe; clients render marks only when the buffer base
// sha matches and the buffer is clean.
type SourceAttributionResponse struct {
	HeadSha256 string                      `json:"head_sha256"`
	Intervals  []SourceAttributionInterval `json:"intervals"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceAttributionResponse) MarshalJSON() ([]byte, error) {
	type wire SourceAttributionResponse
	value := wire(v)
	if value.Intervals == nil {
		value.Intervals = []SourceAttributionInterval{}
	}
	return literaljson.Marshal(value)
}

// SourceChange One host-authoritative or external filesystem transition. Rename carries from_path; agent/user changes may carry attribution and after_sha256.
type SourceChange struct {
	RootID string `json:"root_id"`
	// Root-relative path after the change (destination for rename).
	Path string `json:"path"`
	// Source root for a rename across roots.
	FromRootID string `json:"from_root_id,omitempty"`
	// Path before a rename, relative to from_root_id when present and root_id otherwise.
	FromPath string `json:"from_path,omitempty"`
	// Paths of open documents a rename left behind, relative like from_path, because unsaved text holds their new path. Every other document at or below from_path went with it.
	StayingDocuments []string           `json:"staying_documents,omitempty"`
	Op               SourceChangeOp     `json:"op"`
	Origin           SourceChangeOrigin `json:"origin"`
	// Entry kind after an upsert; omitted when unknown or deleted.
	IsDir *bool `json:"is_dir,omitempty"`
	// Producing session attribution; never event-delivery scope.
	SessionID  string `json:"session_id,omitempty"`
	WorkerID   string `json:"worker_id,omitempty"`
	Turn       int    `json:"turn,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	// Hex SHA-256 of content after a host write; omit for external and delete.
	AfterSHA256 string    `json:"after_sha256,omitempty"`
	ChangedAt   time.Time `json:"changed_at"`
}

// SourceChangesEvent A bounded set of filesystem transitions for one physical source workspace. Resync means the path set overflowed or exact transitions are unavailable; clients rehydrate their loaded projection.
type SourceChangesEvent struct {
	ProjectID     string              `json:"project_id"`
	WorkspaceID   string              `json:"workspace_id"`
	WorkspaceKind SourceWorkspaceKind `json:"workspace_kind"`
	Changes       []SourceChange      `json:"changes"`
	Resync        bool                `json:"resync"`
	// A git ref surface moved in this window — possibly with no file changes at all (a commit). Consumers refresh git-derived comparisons even when changes is empty.
	GitChanged bool `json:"git_changed,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceChangesEvent) MarshalJSON() ([]byte, error) {
	type wire SourceChangesEvent
	value := wire(v)
	if value.Changes == nil {
		value.Changes = []SourceChange{}
	}
	return literaljson.Marshal(value)
}

// SourceChatLocation A place outside the project where a root chat has worked. A Files tree view for the chat lists each visible location as a root whose id is the location id; its rows address files by the location and their path under the anchor.
type SourceChatLocation struct {
	ID string `json:"id"`
	// The root chat the location belongs to.
	SessionID string `json:"session_id"`
	// The worker whose row under Workers holds this location. Absent for a location in the outside section.
	WorkspaceKey string `json:"workspace_key,omitempty"`
	// The project's outside namespace, which addresses the location's files in source history.
	RootID string `json:"root_id"`
	// The anchor's outside-namespace path, its host path without the leading slash.
	Anchor string `json:"anchor"`
	// The anchor's host path.
	Path string `json:"path"`
	// What the location is anchored at: a repository work tree, a folder, or one protected file listed alone.
	Kind string `json:"kind"`
	// The anchor's name for display.
	Label string `json:"label"`
	// Hidden from the chat's Files section. Hiding revokes and deletes nothing.
	Hidden bool `json:"hidden"`
	// Whether the host can still address the observed location.
	Available bool                  `json:"available"`
	Access    *SourceLocationAccess `json:"access,omitempty"`
}

// SourceCommandWindow One host-run command's observation window: the span of a command
// tool call during which reconcile passes attribute the file
// changes they observe to that command, and admit files the window's
// start inventory did not hold. Effects reference it by command_id. It
// states when a change was observed, never that the process wrote the
// bytes: an edit made in another editor while the command ran lands
// here too, and the label says so.
type SourceCommandWindow struct {
	ID string `json:"id"`
	// Chat whose tool call ran the command; its effects answer that chat's turn and session lenses.
	SessionID  string  `json:"session_id"`
	Turn       int     `json:"turn"`
	ToolCallID *string `json:"tool_call_id,omitempty"`
	// The tool that ran the command — command or verify.
	ToolName *string `json:"tool_name"`
	// The canonical command line, with secret references rather than values.
	CommandLine string                   `json:"command_line"`
	State       SourceCommandWindowState `json:"state"`
	// How the pass that ended the window selected files. `scope` means every directory the root's source scope admitted was observed; `scope_bounded` means a walk budget stopped the observation short of the scope. Omitted while running.
	AdmissionMode *string `json:"admission_mode,omitempty"`
	// Position on the project's source-history clock, taken when the command started.
	Ordinal   int64     `json:"ordinal"`
	StartedAt time.Time `json:"started_at"`
	// When the window ended; omitted while running.
	EndedAt *time.Time `json:"ended_at,omitempty"`
	// One entry per folder the window covered: its attached roots and the
	// command's write roots beyond the project. A folder appears once its
	// observation is decided.
	Coverage []SourceWindowFolderCoverage `json:"coverage,omitempty"`
}

// SourceCommitComparison Current Git comparison addressed by root_id and path, independent of
// recorded effects. No event, timestamp or author is inferred from Git
// status. file_id on the containing row is empty without retained history.
type SourceCommitComparison struct {
	// Full HEAD object id; empty before the first commit.
	Head string `json:"head"`
	// Two-column porcelain-v2 index/worktree status, or ?? for untracked.
	Status string         `json:"status"`
	Op     SourceChangeOp `json:"op"`
	// Availability of current content; metadata-only paths remain listed.
	Availability string `json:"availability"`
	// Only the latest recorded history fits this row; all retained versions remain available in the file version picker.
	HistoryTruncated bool `json:"history_truncated"`
}

// SourceCommitRestoreRequest Restores the file's bytes as one commit holds them. The bytes come
// from the repository object store and are verified against blob_oid
// before anything is written; the mutation lands through the ledger's
// write door as an ordinary attributed restore.
type SourceCommitRestoreRequest struct {
	// Idempotency key for this restore attempt.
	OperationID string `json:"operation_id"`
	// Logical file identity shown by the version picker.
	FileID string `json:"file_id"`
	// Root whose repository holds the commit and receives the restore.
	RootID string `json:"root_id"`
	// The file's current root-relative path — the restore target.
	Path string `json:"path"`
	// The file's path at the commit, toplevel-relative, from the listed lineage.
	SourcePath string `json:"source_path"`
	// Object id of the bytes being restored; the fetched content must hash to it.
	BlobOid string `json:"blob_oid"`
	// Reviewed current tip for compare-and-swap protection.
	Base SourceTip `json:"base"`
}

// SourceCommitRestoreResponse
type SourceCommitRestoreResponse struct {
	Commit string `json:"commit"`
	// The retained pre-restore state, the exact Undo target.
	PreviousVersionID string         `json:"previous_version_id,omitempty"`
	FileID            string         `json:"file_id"`
	RootID            string         `json:"root_id"`
	Path              string         `json:"path"`
	State             SourceTipState `json:"state"`
	Sha256            string         `json:"sha256,omitempty"`
	Changed           bool           `json:"changed"`
}

// SourceCommitRoot
type SourceCommitRoot struct {
	RootID string `json:"root_id"`
	// Full HEAD object id; empty before the first commit.
	Head      string `json:"head"`
	Available bool   `json:"available"`
	Error     string `json:"error,omitempty"`
}

// SourceComparison Exact endpoints painted by a Walk effect or version selection. Both
// endpoints are present when in_range is true and omitted when it is
// false — a lens with no effect for the file has no endpoints to
// describe, and inventing empty ones would report states outside the
// values each side declares.
type SourceComparison struct {
	// True when content exceeds the inline byte cap and full diff requires paged comparison views.
	Truncated bool `json:"truncated"`
	// The unread boundary used for this presentation comparison. Open views retain it until the reader leaves.
	PresentationAfterOrdinal *int64 `json:"presentation_after_ordinal,omitempty"`
	// Present when the endpoints share text identities; both endpoints retain their actual saved bytes.
	Attribution *SourceComparisonAttribution `json:"attribution,omitempty"`
	// False only when a requested lens contains no effect for the file.
	InRange  bool           `json:"in_range"`
	EffectID string         `json:"effect_id,omitempty"`
	FileID   string         `json:"file_id,omitempty"`
	Op       SourceChangeOp `json:"op,omitempty"`
	// Present only when in_range is true.
	Before *SourceComparisonSide `json:"before,omitempty"`
	// Present only when in_range is true.
	After *SourceComparisonSide `json:"after,omitempty"`
	// True when root_id or path differs between the endpoints.
	LocationChanged bool `json:"location_changed"`
	// True when attribution marks omit the person's own edits. Saved endpoints are unchanged.
	UserEditsUnmarked bool `json:"user_edits_unmarked,omitempty"`
}

// SourceComparisonAnchor
type SourceComparisonAnchor struct {
	Row int `json:"row"`
}

// SourceComparisonAttribution Changed ranges in UTF-16 coordinates, using collaborative character identities or recorded file deltas. Other chats remain visible as context. Missing authors remain unknown.
type SourceComparisonAttribution struct {
	Before []SourceAttributedText `json:"before"`
	After  []SourceAttributedText `json:"after"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceComparisonAttribution) MarshalJSON() ([]byte, error) {
	type wire SourceComparisonAttribution
	value := wire(v)
	if value.Before == nil {
		value.Before = []SourceAttributedText{}
	}
	if value.After == nil {
		value.After = []SourceAttributedText{}
	}
	return literaljson.Marshal(value)
}

// SourceComparisonDetails
type SourceComparisonDetails struct {
	Summary                  *SourceComparisonSummary `json:"summary,omitempty"`
	InRange                  bool                     `json:"in_range"`
	LocationChanged          bool                     `json:"location_changed"`
	EffectID                 string                   `json:"effect_id,omitempty"`
	FileID                   string                   `json:"file_id,omitempty"`
	Op                       SourceChangeOp           `json:"op,omitempty"`
	PresentationAfterOrdinal *int64                   `json:"presentation_after_ordinal,omitempty"`
	UserEditsUnmarked        bool                     `json:"user_edits_unmarked,omitempty"`
	Before                   *SourceReaderEndpoint    `json:"before,omitempty"`
	After                    *SourceReaderEndpoint    `json:"after,omitempty"`
}

// SourceComparisonDigest One comparison's measure. A failed source carries failure and nothing else.
type SourceComparisonDigest struct {
	// False when the source holds no change for the file, which is a valid answer.
	InRange bool                     `json:"in_range"`
	Summary *SourceComparisonSummary `json:"summary,omitempty"`
	// Rows a changes presentation of this comparison holds: every changed and context row, and one per folded run of unchanged rows.
	ChangesRows int `json:"changes_rows,omitempty"`
	// Folded runs among changes_rows.
	ChangesFolds int                `json:"changes_folds,omitempty"`
	Failure      *SourceViewFailure `json:"failure,omitempty"`
}

// SourceComparisonDigestRequest Comparisons to measure without opening a view. Retained, current and text sources need a view or carry their own text, so they are rejected.
type SourceComparisonDigestRequest struct {
	SessionID string                     `json:"session_id,omitempty"`
	Sources   []SourceComparisonSelector `json:"sources"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceComparisonDigestRequest) MarshalJSON() ([]byte, error) {
	type wire SourceComparisonDigestRequest
	value := wire(v)
	if value.Sources == nil {
		value.Sources = []SourceComparisonSelector{}
	}
	return literaljson.Marshal(value)
}

// SourceComparisonDigests
type SourceComparisonDigests struct {
	// One digest per requested source, in request order.
	Digests []SourceComparisonDigest `json:"digests"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceComparisonDigests) MarshalJSON() ([]byte, error) {
	type wire SourceComparisonDigests
	value := wire(v)
	if value.Digests == nil {
		value.Digests = []SourceComparisonDigest{}
	}
	return literaljson.Marshal(value)
}

// SourceComparisonFold
type SourceComparisonFold struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// SourceComparisonFrame
type SourceComparisonFrame struct {
	Kind               string           `json:"kind"`
	ViewID             string           `json:"view_id"`
	IntentRevision     string           `json:"intent_revision"`
	ProjectionRevision string           `json:"projection_revision"`
	Extent             SourceViewExtent `json:"extent"`
	Span               SourceViewSpan   `json:"span"`
	// Resolved anchor plus offset before subtracting before, in this snapshot. Present on anchored reads, including when leading context is clamped at the beginning.
	Target *int64                 `json:"target,omitempty"`
	Anchor SourceComparisonAnchor `json:"anchor"`
	Rows   []SourceReaderRow      `json:"rows"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceComparisonFrame) MarshalJSON() ([]byte, error) {
	type wire SourceComparisonFrame
	value := wire(v)
	if value.Rows == nil {
		value.Rows = []SourceReaderRow{}
	}
	return literaljson.Marshal(value)
}

// SourceComparisonIntent
type SourceComparisonIntent struct {
	Mode     SourceComparisonDisplayMode `json:"mode"`
	Expanded []SourceComparisonFold      `json:"expanded,omitempty"`
}

// SourceComparisonLocation
type SourceComparisonLocation struct {
	Kind               string                 `json:"kind"`
	ViewID             string                 `json:"view_id"`
	ProjectionRevision string                 `json:"projection_revision"`
	Index              int64                  `json:"index"`
	Visible            bool                   `json:"visible"`
	Anchor             SourceComparisonAnchor `json:"anchor"`
}

// SourceComparisonSearchPage
type SourceComparisonSearchPage struct {
	Kind               string              `json:"kind"`
	ViewID             string              `json:"view_id"`
	ProjectionRevision string              `json:"projection_revision"`
	NextCursor         string              `json:"next_cursor"`
	Complete           bool                `json:"complete"`
	Matches            []SourceReaderMatch `json:"matches"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceComparisonSearchPage) MarshalJSON() ([]byte, error) {
	type wire SourceComparisonSearchPage
	value := wire(v)
	if value.Matches == nil {
		value.Matches = []SourceReaderMatch{}
	}
	return literaljson.Marshal(value)
}

// SourceComparisonSide One exact immutable endpoint. Availability is explicit because version
// identity and metadata remain explicit for metadata-only captures and
// unexpectedly unavailable content.
type SourceComparisonSide struct {
	// Empty for working-file, repository-object, and carried-start endpoints.
	VersionID    string                    `json:"version_id,omitempty"`
	RootID       string                    `json:"root_id,omitempty"`
	Path         string                    `json:"path,omitempty"`
	State        SourceVersionState        `json:"state"`
	Sha256       string                    `json:"sha256,omitempty"`
	SizeBytes    int64                     `json:"size_bytes"`
	Availability SourceContentAvailability `json:"availability"`
	Reason       string                    `json:"reason,omitempty"`
	// Exact decoded text when availability is available; otherwise empty.
	Content string `json:"content"`
	// Secret spans computed over content when availability is available. Offsets refer to the exact content string in this side. Omitted when screening is unavailable or this side has no readable text.
	SecretScreen *SecretScreen `json:"secret_screen,omitempty"`
}

// SourceComparisonSummary
type SourceComparisonSummary struct {
	Before          SourceReaderSide         `json:"before"`
	After           SourceReaderSide         `json:"after"`
	Added           int                      `json:"added"`
	Removed         int                      `json:"removed"`
	Rows            int                      `json:"rows"`
	ChangeAreas     []SourceReaderChangeArea `json:"change_areas"`
	ChangeAreaCount int                      `json:"change_area_count"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceComparisonSummary) MarshalJSON() ([]byte, error) {
	type wire SourceComparisonSummary
	value := wire(v)
	if value.ChangeAreas == nil {
		value.ChangeAreas = []SourceReaderChangeArea{}
	}
	return literaljson.Marshal(value)
}

// SourceComparisonView
type SourceComparisonView struct {
	Kind               string                   `json:"kind"`
	ID                 string                   `json:"id"`
	IntentRevision     string                   `json:"intent_revision"`
	ProjectionRevision string                   `json:"projection_revision"`
	State              SourceViewState          `json:"state"`
	Extent             SourceViewExtent         `json:"extent"`
	ExpiresAt          time.Time                `json:"expires_at"`
	Failure            *SourceViewFailure       `json:"failure,omitempty"`
	Intent             SourceComparisonIntent   `json:"intent"`
	Comparison         *SourceComparisonDetails `json:"comparison,omitempty"`
}

// SourceComparisonViewCreate
type SourceComparisonViewCreate struct {
	Kind        string `json:"kind"`
	OperationID string `json:"operation_id"`
	// Stable window identity shared with editor requests; grants no authority.
	ClientID    string                   `json:"client_id"`
	SessionID   string                   `json:"session_id,omitempty"`
	WorktreeIds []string                 `json:"worktree_ids,omitempty"`
	Source      SourceComparisonSelector `json:"source"`
	Intent      SourceComparisonIntent   `json:"intent"`
}

// SourceComparisonViewUpdate
type SourceComparisonViewUpdate struct {
	Kind                   string                 `json:"kind"`
	OperationID            string                 `json:"operation_id"`
	ExpectedIntentRevision string                 `json:"expected_intent_revision"`
	Intent                 SourceComparisonIntent `json:"intent"`
}

// SourceContext Host-recorded source context supplied with this message; independent of evidence and filesystem inventory.
type SourceContext struct {
	Locations []NavigationTarget `json:"locations"`
	Truncated bool               `json:"truncated"`
	View      *ViewContext       `json:"view,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceContext) MarshalJSON() ([]byte, error) {
	type wire SourceContext
	value := wire(v)
	if value.Locations == nil {
		value.Locations = []NavigationTarget{}
	}
	return literaljson.Marshal(value)
}

// SourceContributor One author of a change. Identity fields the contribution does not have are omitted.
type SourceContributor struct {
	Origin SourceChangeOrigin `json:"origin"`
	// Chat that made the change; omitted for external contributions.
	SessionID string `json:"session_id,omitempty"`
	Turn      int    `json:"turn"`
	// Person who wrote user-origin text; omitted for agent and external contributions.
	PersonID   string `json:"person_id,omitempty"`
	ActorLabel string `json:"actor_label"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	ToolName   string `json:"tool_name,omitempty"`
	WorkerID   string `json:"worker_id,omitempty"`
}

// SourceDefinitionCandidate One declaration. Mentions never appear here.
type SourceDefinitionCandidate struct {
	RootID string `json:"root_id"`
	// Root-relative path of the declaring file
	Path string `json:"path"`
	// 1-based declaration line
	Line int              `json:"line"`
	Kind SourceSymbolKind `json:"kind"`
	// Trimmed declaration line text
	Snippet string `json:"snippet"`
}

// SourceDefinitionRequest The name at a place in a file. Its unsaved text counts when the file is
// open. Without a line the answer is every declaration with
// that name.
type SourceDefinitionRequest struct {
	// Also look for declarations with this name in dependency, build and nested checkout directories. Omitted means false.
	IncludeDependencies bool `json:"include_dependencies,omitempty"`
	// Attached root of the file (active root)
	RootID string `json:"root_id,omitempty"`
	// Root-relative path of the file that holds the name
	Path string `json:"path"`
	// The name as the file spells it
	Symbol string `json:"symbol"`
	// 1-based line of the name
	Line int `json:"line,omitempty"`
	// 1-based column of the name's first character, in UTF-16 units. Omitted takes the first occurrence on the line.
	Column int `json:"column,omitempty"`
}

// SourceDefinitionResponse The declarations the name refers to. When the source does not decide
// that, every declaration with the name, nearest first. Zero candidates
// is a successful answer. truncated is true when caps, incomplete discovery,
// read failures, or unavailable roots prevent an exhaustive lookup.
type SourceDefinitionResponse struct {
	Candidates []SourceDefinitionCandidate `json:"candidates"`
	// True whenever the lookup could not establish exhaustive coverage
	Truncated bool `json:"truncated"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceDefinitionResponse) MarshalJSON() ([]byte, error) {
	type wire SourceDefinitionResponse
	value := wire(v)
	if value.Candidates == nil {
		value.Candidates = []SourceDefinitionCandidate{}
	}
	return literaljson.Marshal(value)
}

// SourceDeletedFile The last recorded deletion at this exact path in this workspace, with its preceding immutable state. Never an editable working file.
type SourceDeletedFile struct {
	DeletedAt time.Time                `json:"deleted_at"`
	Previous  SourceReaderEndpoint     `json:"previous"`
	Source    *VersionComparisonSource `json:"source,omitempty"`
}

// SourceDirEntry One immediate child of a browsed directory.
type SourceDirEntry struct {
	Name string `json:"name"`
	// True for directories (symlinks classify by their target)
	IsDir bool `json:"is_dir"`
}

// SourceDirListing One directory level under an attached root for the Files tree.
// Entries are sorted folders first, then case-insensitive by name.
type SourceDirListing struct {
	// Physical root-set identity used to produce this listing.
	WorkspaceID string `json:"workspace_id"`
	RootID      string `json:"root_id"`
	// Normalized root-relative directory; "." is the root folder
	Dir string `json:"dir"`
	// Whether host filesystem observation covers this directory. A truncated watch covers some directories and not others, so this is answered per listing rather than per root. False tells visible clients to revalidate this directory on a bounded timer.
	WatchComplete bool             `json:"watch_complete"`
	Entries       []SourceDirEntry `json:"entries"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceDirListing) MarshalJSON() ([]byte, error) {
	type wire SourceDirListing
	value := wire(v)
	if value.Entries == nil {
		value.Entries = []SourceDirEntry{}
	}
	return literaljson.Marshal(value)
}

// SourceFileCommit One commit of the file's git lineage, followed across renames. A
// commit whose blob equals a retained version's bytes names it in
// matches_version_id — one state, both identities. A commit whose bytes
// the tracked working tree never held either names the observed ref
// movement that brought it (arrival_git_change_id) or stands in the
// git-history era. Timestamps are git's own claims and are display
// metadata, never an ordering authority.
type SourceFileCommit struct {
	Commit      string    `json:"commit"`
	Subject     string    `json:"subject"`
	AuthorName  *string   `json:"author_name,omitempty"`
	AuthoredAt  time.Time `json:"authored_at"`
	CommittedAt time.Time `json:"committed_at"`
	// The file's path at this commit, relative to the repository toplevel — the address the commit resolves, whatever the file is called today.
	SourcePath string `json:"source_path"`
	// Full git object id of the file's bytes at this commit; omitted when the commit removed the file.
	BlobOid *string `json:"blob_oid,omitempty"`
	// Retained version holding byte-identical content, by derived blob object id; the picker renders one row carrying both identities.
	MatchesVersionID *string `json:"matches_version_id,omitempty"`
	// Id of the entry in this response's arrivals list — the observed ref movement whose window first made this commit reachable. Omitted when unknown or pre-tracking.
	ArrivalGitChangeID *string `json:"arrival_git_change_id,omitempty"`
}

// SourceFileVersion One retained state of a logical file. States a recorded effect produced
// carry operation_id, effect_id, op, origin, and cause; states the ledger
// kept without a causing action — a tracked baseline, a preserved
// pre-image — omit all five. Absence is the signal that no action is
// known, never an empty action.
//
// An agent edit held in the person's open document is the third kind: it
// names its operation, origin, and cause, but no effect and no op,
// because nothing reached the working file. landing states that, and is
// the only place a state's bytes were never the file's own.
type SourceFileVersion struct {
	// Authors of the publication; omitted for retained states without a producing effect.
	Contributors []SourceContributor `json:"contributors,omitempty"`
	ID           string              `json:"id"`
	FileID       string              `json:"file_id"`
	// Which kind of tree retained this state. A worker state names its overlay through worker_id.
	WorkspaceKind        SourceWorkspaceKind `json:"workspace_kind"`
	ParentVersionID      *string             `json:"parent_version_id,omitempty"`
	DerivedFromVersionID *string             `json:"derived_from_version_id,omitempty"`
	OperationID          *string             `json:"operation_id,omitempty"`
	EffectID             *string             `json:"effect_id,omitempty"`
	RootID               string              `json:"root_id"`
	Path                 string              `json:"path"`
	State                SourceVersionState  `json:"state"`
	ContentSha256        string              `json:"content_sha256,omitempty"`
	SizeBytes            int64               `json:"size_bytes"`
	CaptureState         SourceCaptureState  `json:"capture_state"`
	CaptureReason        string              `json:"capture_reason,omitempty"`
	CaptureQuality       string              `json:"capture_quality"`
	// Where these bytes landed. working_file is every state the file itself held; editor_document is an agent edit that landed in the person's open document and never reached disk, retained so they can restore it after a reload or a discard.
	Landing string `json:"landing"`
	// Omitted when no recorded effect produced this state.
	Op *SourceChangeOp `json:"op,omitempty"`
	// Position on the project's source-history clock, and the exclusive cursor for the next page.
	Ordinal int64 `json:"ordinal"`
	// Omitted when no recorded operation produced this state.
	Origin     *SourceChangeOrigin `json:"origin,omitempty"`
	Cause      *string             `json:"cause,omitempty"`
	ActorLabel *string             `json:"actor_label,omitempty"`
	SessionID  *string             `json:"session_id,omitempty"`
	WorkerID   *string             `json:"worker_id,omitempty"`
	Turn       int                 `json:"turn"`
	ToolCallID *string             `json:"tool_call_id,omitempty"`
	BatchID    *string             `json:"batch_id,omitempty"`
	// The observed ref movement the producing operation traced this state to; omitted for states with no git cause.
	GitChange *SourceGitChange `json:"git_change,omitempty"`
	// The command observation window open when this state was observed; omitted for states no window covered.
	Command   *SourceCommandWindow `json:"command,omitempty"`
	CreatedAt time.Time            `json:"created_at"`
}

// SourceFileVersionsResponse
type SourceFileVersionsResponse struct {
	FileID string `json:"file_id"`
	// Tracked primary-workspace head for this logical file; absent also covers a worker-only file.
	Current  SourceTip           `json:"current"`
	Versions []SourceFileVersion `json:"versions"`
	// One page of the file's git lineage, newest first. Empty under every git_history_state except available, where an empty list is the answer: the file has no commits under its tracked path.
	Commits []SourceFileCommit `json:"commits"`
	// The observed ref movements this page's commits name as their arrival.
	Arrivals []SourceGitChange `json:"arrivals"`
	// Whether the lane was asked and what came back. Read it before reading commits: only available makes an empty list a statement about the file, and timed_out and failed are facts about the query that must never be presented as an absence of history.
	GitHistoryState SourceGitHistoryState `json:"git_history_state"`
	// When the ledger first retained a state of this file — the boundary between the observed timeline and history reconstructed from git.
	TrackedAt *time.Time `json:"tracked_at,omitempty"`
	// Opaque cursor continuing every requested lane that holds more. Omitted when all are exhausted.
	NextCursor string `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceFileVersionsResponse) MarshalJSON() ([]byte, error) {
	type wire SourceFileVersionsResponse
	value := wire(v)
	if value.Versions == nil {
		value.Versions = []SourceFileVersion{}
	}
	if value.Commits == nil {
		value.Commits = []SourceFileCommit{}
	}
	if value.Arrivals == nil {
		value.Arrivals = []SourceGitChange{}
	}
	return literaljson.Marshal(value)
}

// SourceFormatSettings Formatting settings that each tool's configuration declares for one
// root-addressed path. A tool appears only when a configuration it reads
// is in effect for the path.
type SourceFormatSettings struct {
	// Normalized repo-relative path (slash-separated)
	Path string `json:"path"`
	// Attached root that holds the path
	RootID string `json:"root_id"`
	// One entry per tool with configuration in effect, in catalog order.
	Sources []FormatSettingsSource `json:"sources"`
	// File names the resolution reads. A change to a file with one of
	// these names can change the settings of paths beneath it.
	ConfigNames []string `json:"config_names"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceFormatSettings) MarshalJSON() ([]byte, error) {
	type wire SourceFormatSettings
	value := wire(v)
	if value.Sources == nil {
		value.Sources = []FormatSettingsSource{}
	}
	if value.ConfigNames == nil {
		value.ConfigNames = []string{}
	}
	return literaljson.Marshal(value)
}

// SourceGitChange One observed git ref movement, stated from git's own records (HEAD and
// the reflog) at observation time. Effects recorded by the pass that
// observed the movement reference it as their cause; a movement that
// changed no tracked file bytes — a bare commit — stands alone. The
// invoking chat, turn, and tool call are absent for an unaffiliated
// movement.
type SourceGitChange struct {
	// Invoking chat.
	SessionID  string              `json:"session_id,omitempty"`
	Turn       int                 `json:"turn,omitempty"`
	ToolCallID string              `json:"tool_call_id,omitempty"`
	ToolName   string              `json:"tool_name,omitempty"`
	ID         string              `json:"id"`
	RootID     string              `json:"root_id"`
	Kind       SourceGitChangeKind `json:"kind"`
	FromCommit *string             `json:"from_commit,omitempty"`
	ToCommit   *string             `json:"to_commit,omitempty"`
	// Short branch name before the movement; omitted when detached or unknown.
	FromRef *string `json:"from_ref,omitempty"`
	// Short branch name after the movement; omitted when detached or unknown.
	ToRef *string `json:"to_ref,omitempty"`
	// Git's own subject for the movement — a commit message subject, a checkout description, or the raw reflog action for kind other.
	Detail *string `json:"detail,omitempty"`
	// Position on the project's source-history clock, shared with effects and versions.
	Ordinal    int64     `json:"ordinal"`
	ObservedAt time.Time `json:"observed_at"`
}

// SourceGitCommitDetails
type SourceGitCommitDetails struct {
	Hash        string    `json:"hash"`
	Parents     []string  `json:"parents"`
	Message     string    `json:"message"`
	AuthorName  string    `json:"author_name"`
	AuthoredAt  time.Time `json:"authored_at"`
	CommittedAt time.Time `json:"committed_at"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceGitCommitDetails) MarshalJSON() ([]byte, error) {
	type wire SourceGitCommitDetails
	value := wire(v)
	if value.Parents == nil {
		value.Parents = []string{}
	}
	return literaljson.Marshal(value)
}

// SourceGitReview
type SourceGitReview struct {
	Change SourceGitChange        `json:"change"`
	Commit SourceGitCommitDetails `json:"commit"`
	// True compares the destination commit with its selected parent; false compares the recorded movement endpoints.
	CommitComparison bool `json:"commit_comparison"`
	// Empty only for an initial commit compared with the empty tree.
	BeforeCommit string                `json:"before_commit"`
	AfterCommit  string                `json:"after_commit"`
	Files        []SourceGitReviewFile `json:"files"`
	// Complete count within the attached root.
	FilesTotal int    `json:"files_total"`
	Insertions int    `json:"insertions"`
	Deletions  int    `json:"deletions"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceGitReview) MarshalJSON() ([]byte, error) {
	type wire SourceGitReview
	value := wire(v)
	if value.Files == nil {
		value.Files = []SourceGitReviewFile{}
	}
	return literaljson.Marshal(value)
}

// SourceGitReviewFile
type SourceGitReviewFile struct {
	// Root-relative path in the comparison; deleted paths retain their old address.
	Path       string         `json:"path"`
	BeforePath string         `json:"before_path"`
	Op         SourceChangeOp `json:"op"`
	BeforeMode string         `json:"before_mode"`
	AfterMode  string         `json:"after_mode"`
	BeforeOid  string         `json:"before_oid"`
	AfterOid   string         `json:"after_oid"`
	Insertions int            `json:"insertions"`
	Deletions  int            `json:"deletions"`
	Binary     bool           `json:"binary"`
}

// SourceHistoryAction The host-owned lifecycle operation currently available in one history direction.
type SourceHistoryAction struct {
	ID string `json:"id"`
	// Sentence-case action label suitable for a button tooltip or menu row.
	Label string `json:"label"`
	// trash is a Files deletion that moved the entry to the system Trash; delete is an agent deletion that removed it from disk. Both keep a complete recovery copy.
	Kind   string `json:"kind"`
	RootID string `json:"root_id"`
	// Root-relative path the history action will create, remove, or move.
	Path     string `json:"path"`
	FromPath string `json:"from_path,omitempty"`
	ToPath   string `json:"to_path,omitempty"`
	IsDir    bool   `json:"is_dir"`
	// True when the action removes or retargets the current project path and dirty editor state must be resolved first.
	RemovesPath bool `json:"removes_path"`
}

// SourceHistoryMutationRequest
type SourceHistoryMutationRequest struct {
	// Stable mutation identity; exact retries return the original result.
	OperationID string `json:"operation_id"`
	// Exact undo or redo head displayed to the user; a moved head returns 409.
	ExpectedEntryID string `json:"expected_entry_id"`
}

// SourceHistoryMutationResponse Canonical filesystem transition produced by undo or redo.
type SourceHistoryMutationResponse struct {
	EntryID  string         `json:"entry_id"`
	RootID   string         `json:"root_id"`
	Path     string         `json:"path"`
	FromPath string         `json:"from_path,omitempty"`
	Op       SourceChangeOp `json:"op"`
	IsDir    bool           `json:"is_dir"`
}

// SourceHistoryState Current host-authoritative lifecycle history heads for one project.
type SourceHistoryState struct {
	Undo *SourceHistoryAction `json:"undo"`
	Redo *SourceHistoryAction `json:"redo"`
}

// SourceIndexCoverageEvent One root's file index coverage after a pass starts, its first readable generation, its final generation, or a failure. Batches within a pass publish nothing. Counts and resources come from the source index summary.
type SourceIndexCoverageEvent struct {
	ProjectID         string           `json:"project_id"`
	RootID            string           `json:"root_id"`
	State             SourceIndexState `json:"state"`
	DiscoveryComplete bool             `json:"discovery_complete"`
	Refreshing        bool             `json:"refreshing"`
	// The root's published generation; zero before its first.
	Revision uint64 `json:"revision"`
	Error    string `json:"error,omitempty"`
}

// SourceIndexResource
type SourceIndexResource struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
}

// SourceIndexRootCoverage Readability and coverage are independent; completed discovery can still have omissions.
type SourceIndexRootCoverage struct {
	RootID             string           `json:"root_id"`
	State              SourceIndexState `json:"state"`
	DiscoveryComplete  bool             `json:"discovery_complete"`
	Refreshing         bool             `json:"refreshing"`
	BoundedDirectories int              `json:"bounded_directories"`
	FailedDirectories  int              `json:"failed_directories"`
	Error              string           `json:"error,omitempty"`
}

// SourceIndexRootSummary
type SourceIndexRootSummary struct {
	RootID    string                `json:"root_id"`
	FileCount int                   `json:"file_count"`
	Resources []SourceIndexResource `json:"resources"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceIndexRootSummary) MarshalJSON() ([]byte, error) {
	type wire SourceIndexRootSummary
	value := wire(v)
	if value.Resources == nil {
		value.Resources = []SourceIndexResource{}
	}
	return literaljson.Marshal(value)
}

// SourceIndexSummary Counts and resources from readable generations, with explicit omissions and pending work for every selected root.
type SourceIndexSummary struct {
	State      SourceIndexState          `json:"state"`
	Revision   uint64                    `json:"revision"`
	Refreshing bool                      `json:"refreshing"`
	Coverage   []SourceIndexRootCoverage `json:"coverage"`
	// Milliseconds until the next poll while results are pending; increases with elapsed work time.
	RetryAfterMs int                      `json:"retry_after_ms,omitempty"`
	FileCount    int                      `json:"file_count"`
	Roots        []SourceIndexRootSummary `json:"roots"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceIndexSummary) MarshalJSON() ([]byte, error) {
	type wire SourceIndexSummary
	value := wire(v)
	if value.Coverage == nil {
		value.Coverage = []SourceIndexRootCoverage{}
	}
	if value.Roots == nil {
		value.Roots = []SourceIndexRootSummary{}
	}
	return literaljson.Marshal(value)
}

// SourceInventoryState Project-scoped background source inventory lifecycle. Session creation never waits for this state.
type SourceInventoryState struct {
	Status string `json:"status"`
	// True only when the indexed snapshot matches the current roots generation.
	Complete        bool  `json:"complete"`
	RootsGeneration int   `json:"roots_generation"`
	IndexedFiles    int64 `json:"indexed_files"`
	// Content-addressed identity of the complete published source manifest.
	SourceSnapshotID string `json:"source_snapshot_id,omitempty"`
	// Process generation vector proven stable when the snapshot was published.
	WorktreeEpoch string     `json:"worktree_epoch,omitempty"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
	CompletedAt   *time.Time `json:"completed_at,omitempty"`
}

// SourceLocationAccess The strongest active saved approval covering this location or a path within it.
type SourceLocationAccess struct {
	Path      string     `json:"path"`
	Mode      string     `json:"mode"`
	Tree      bool       `json:"tree"`
	Scope     string     `json:"scope"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// SourceOperationEvent A file operation's status after a persisted transition or progress save; the same shape the operation list returns.
type SourceOperationEvent struct {
	ProjectID string                `json:"project_id"`
	Operation SourceOperationStatus `json:"operation"`
}

// SourceOperationList
type SourceOperationList struct {
	Operations []SourceOperationStatus `json:"operations"`
	NextCursor string                  `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceOperationList) MarshalJSON() ([]byte, error) {
	type wire SourceOperationList
	value := wire(v)
	if value.Operations == nil {
		value.Operations = []SourceOperationStatus{}
	}
	return literaljson.Marshal(value)
}

// SourceOperationStatus Durable file operation identified by its mutation operation_id. Disconnects leave accepted work running; terminal results survive restart.
type SourceOperationStatus struct {
	// The root the request named; absent when it named none.
	RootID   string `json:"root_id,omitempty"`
	Path     string `json:"path"`
	FromPath string `json:"from_path"`
	// Original history head for an undo or redo request; omitted for other operations.
	ExpectedEntryID string               `json:"expected_entry_id,omitempty"`
	OperationID     string               `json:"operation_id"`
	Complete        bool                 `json:"complete"`
	State           SourceOperationState `json:"state"`
	Phase           SourceOperationPhase `json:"phase"`
	Operation       string               `json:"operation"`
	// Cancellation is available before filesystem publication; published changes finish reconciliation and support undo through file history.
	Cancelable       bool           `json:"cancelable"`
	EntriesProcessed int64          `json:"entries_processed"`
	BytesProcessed   int64          `json:"bytes_processed"`
	Result           any            `json:"result,omitempty"`
	Error            *ErrorResponse `json:"error,omitempty"`
	// When the request was first submitted; a retry keeps it.
	CreatedAt time.Time `json:"created_at"`
	// When the request reached its terminal state; present exactly when complete.
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

// SourcePin Named source comparison boundary.
type SourcePin struct {
	ID        string             `json:"id"`
	ProjectID string             `json:"project_id"`
	Label     string             `json:"label,omitempty"`
	CreatedAt time.Time          `json:"created_at"`
	GitHeads  []SourcePinGitHead `json:"git_heads,omitempty"`
}

// SourcePinCreate
type SourcePinCreate struct {
	Label string `json:"label,omitempty"`
}

// SourcePinGitHead The git position one root held when the pin was taken, as last observed before the boundary.
type SourcePinGitHead struct {
	RootID     string `json:"root_id"`
	RepoState  string `json:"repo_state"`
	HeadCommit string `json:"head_commit,omitempty"`
	HeadRef    string `json:"head_ref,omitempty"`
}

// SourcePinList
type SourcePinList struct {
	Pins       []SourcePin `json:"pins"`
	NextCursor string      `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourcePinList) MarshalJSON() ([]byte, error) {
	type wire SourcePinList
	value := wire(v)
	if value.Pins == nil {
		value.Pins = []SourcePin{}
	}
	return literaljson.Marshal(value)
}

// SourcePinUpdate
type SourcePinUpdate struct {
	Label *string `json:"label,omitempty"`
}

// SourcePresentation
type SourcePresentation struct {
	ID   string     `json:"id"`
	View SourceView `json:"view"`
}

// SourcePresentationCompletion The newest effect a Files or Review pane painted for the file. The look
// covers every visible primary-tree effect of the file up to it, whoever
// made them.
type SourcePresentationCompletion struct {
	FileID   string `json:"file_id"`
	EffectID string `json:"effect_id"`
	Ordinal  int64  `json:"ordinal"`
}

// SourcePresentationCreate
type SourcePresentationCreate struct {
	OperationID    string `json:"operation_id"`
	IntentRevision string `json:"intent_revision"`
}

// SourceReaderChangeArea
type SourceReaderChangeArea struct {
	// One-based insertion point or first changed line in the after document.
	AfterLine int `json:"after_line"`
	Added     int `json:"added"`
	Removed   int `json:"removed"`
}

// SourceReaderEndpoint One exact immutable endpoint. Availability is explicit because version
// identity and metadata remain explicit for metadata-only captures and
// unexpectedly unavailable content.
type SourceReaderEndpoint struct {
	// Absent for working-file, repository-object, and carried-start endpoints.
	VersionID    string                    `json:"version_id,omitempty"`
	RootID       string                    `json:"root_id,omitempty"`
	Path         string                    `json:"path,omitempty"`
	State        SourceVersionState        `json:"state"`
	Sha256       string                    `json:"sha256,omitempty"`
	SizeBytes    int64                     `json:"size_bytes"`
	Availability SourceContentAvailability `json:"availability"`
	Reason       string                    `json:"reason,omitempty"`
	// Screening summary for this endpoint. Exact spans arrive with requested rows. Omitted when screening is unavailable or this side has no readable text.
	SecretScreen *SecretScreen `json:"secret_screen,omitempty"`
}

// SourceReaderMatch
type SourceReaderMatch struct {
	Row  int `json:"row"`
	From int `json:"from"`
	To   int `json:"to"`
}

// SourceReaderRow
type SourceReaderRow struct {
	Index int                 `json:"index"`
	End   int                 `json:"end"`
	Kind  SourceReaderRowKind `json:"kind"`
	Text  string              `json:"text"`
	Peer  *SourceReaderRow    `json:"peer,omitempty"`
	// UTF-16 offset within the original line for a bounded fragment.
	Column       int                 `json:"column,omitempty"`
	BeforeLine   int                 `json:"before_line"`
	AfterLine    int                 `json:"after_line"`
	Syntax       []SourceReaderToken `json:"syntax,omitempty"`
	Changed      []SourceReaderSpan  `json:"changed"`
	SecretScreen *SecretScreen       `json:"secret_screen,omitempty"`
	Contributors []SourceContributor `json:"contributors,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceReaderRow) MarshalJSON() ([]byte, error) {
	type wire SourceReaderRow
	value := wire(v)
	if value.Changed == nil {
		value.Changed = []SourceReaderSpan{}
	}
	return literaljson.Marshal(value)
}

// SourceReaderSide
type SourceReaderSide struct {
	Path         string                    `json:"path"`
	SHA256       string                    `json:"sha256"`
	Lines        int                       `json:"lines"`
	Availability SourceContentAvailability `json:"availability"`
}

// SourceReaderSpan
type SourceReaderSpan struct {
	From int `json:"from"`
	To   int `json:"to"`
}

// SourceReaderToken
type SourceReaderToken struct {
	From int    `json:"from"`
	To   int    `json:"to"`
	Kind string `json:"kind"`
}

// SourceRevisionComparison A typed revision resolved in one root's repository to two immutable
// commits. A commit compares with its first parent; the checked-out
// branch compares its tip with its parent; any other local branch
// compares its merge base with HEAD with HEAD; A..B compares A with B,
// and A...B compares their merge base with B.
type SourceRevisionComparison struct {
	RootID string `json:"root_id"`
	// The revision as typed.
	Spec string `json:"spec"`
	Kind string `json:"kind"`
	// Short name for the comparison, such as "a1b2c3d Fix parser" or "topic...HEAD".
	Label string `json:"label"`
	// Full commit id; empty only for a root commit compared with the empty tree.
	BeforeCommit string `json:"before_commit"`
	// Full commit id.
	AfterCommit string `json:"after_commit"`
	// Commit subject when the comparison is one commit against its parent.
	Subject string `json:"subject,omitempty"`
}

// SourceRevisionReview
type SourceRevisionReview struct {
	RootID string `json:"root_id"`
	// Empty compares with the empty tree.
	BeforeCommit string                `json:"before_commit"`
	AfterCommit  string                `json:"after_commit"`
	Files        []SourceGitReviewFile `json:"files"`
	// Complete count within the attached root.
	FilesTotal int    `json:"files_total"`
	Insertions int    `json:"insertions"`
	Deletions  int    `json:"deletions"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceRevisionReview) MarshalJSON() ([]byte, error) {
	type wire SourceRevisionReview
	value := wire(v)
	if value.Files == nil {
		value.Files = []SourceGitReviewFile{}
	}
	return literaljson.Marshal(value)
}

// SourceRevisionsResponse
type SourceRevisionsResponse struct {
	// One comparison per root where the revision resolves, primary root first. Empty when it names nothing.
	Comparisons []SourceRevisionComparison `json:"comparisons"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceRevisionsResponse) MarshalJSON() ([]byte, error) {
	type wire SourceRevisionsResponse
	value := wire(v)
	if value.Comparisons == nil {
		value.Comparisons = []SourceRevisionComparison{}
	}
	return literaljson.Marshal(value)
}

// SourceSearchHighlight A half-open range of Unicode code point offsets into a matched path or name.
type SourceSearchHighlight struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// SourceSearchLocation The one-based line and column, or inclusive line range, a location on the query named. Opening a match goes there.
type SourceSearchLocation struct {
	Line    int `json:"line"`
	Column  int `json:"column,omitempty"`
	EndLine int `json:"end_line,omitempty"`
}

// SourceSearchMatch
type SourceSearchMatch struct {
	RootID string `json:"root_id"`
	Path   string `json:"path"`
	// Ascending, disjoint parts of path the query matched. Empty when the query matched only the root folder's path or was empty.
	Highlights []SourceSearchHighlight `json:"highlights"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceSearchMatch) MarshalJSON() ([]byte, error) {
	type wire SourceSearchMatch
	value := wire(v)
	if value.Highlights == nil {
		value.Highlights = []SourceSearchHighlight{}
	}
	return literaljson.Marshal(value)
}

// SourceSearchOutside An absolute query that exists on this host outside every selected root.
type SourceSearchOutside struct {
	// The path in the host's own spelling.
	Path string `json:"path"`
	Kind string `json:"kind"`
}

// SourceSearchResponse Available file matches, including while other selected roots are preparing or failed. Refresh while refreshing is true; inspect coverage before treating absence as exhaustive.
type SourceSearchResponse struct {
	State      SourceIndexState          `json:"state"`
	Revision   uint64                    `json:"revision"`
	Refreshing bool                      `json:"refreshing"`
	Coverage   []SourceIndexRootCoverage `json:"coverage"`
	// Milliseconds until the next poll while results are pending; increases with elapsed work time.
	RetryAfterMs int `json:"retry_after_ms,omitempty"`
	// Files in rank order. Clients render this order as-is.
	Matches    []SourceSearchMatch   `json:"matches"`
	Location   *SourceSearchLocation `json:"location,omitempty"`
	Outside    *SourceSearchOutside  `json:"outside,omitempty"`
	NextCursor string                `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceSearchResponse) MarshalJSON() ([]byte, error) {
	type wire SourceSearchResponse
	value := wire(v)
	if value.Coverage == nil {
		value.Coverage = []SourceIndexRootCoverage{}
	}
	if value.Matches == nil {
		value.Matches = []SourceSearchMatch{}
	}
	return literaljson.Marshal(value)
}

// SourceSeenFile A file whose latest look is still current, with the effects that look covered.
type SourceSeenFile struct {
	FileID string    `json:"file_id"`
	RootID string    `json:"root_id"`
	Path   string    `json:"path"`
	Tip    SourceTip `json:"tip"`
	// When the look completed.
	SeenAt time.Time `json:"seen_at"`
	// Names the look. Withdrawing it quotes this value.
	ThroughOrdinal int64 `json:"through_ordinal"`
	// Effects the look covered, newest first.
	Effects []SourceWalkEffect `json:"effects"`
	// More effects than listed fell within the look.
	EffectsTruncated bool `json:"effects_truncated"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceSeenFile) MarshalJSON() ([]byte, error) {
	type wire SourceSeenFile
	value := wire(v)
	if value.Effects == nil {
		value.Effects = []SourceWalkEffect{}
	}
	return literaljson.Marshal(value)
}

// SourceSeenList
type SourceSeenList struct {
	// Newest look first.
	Files []SourceSeenFile `json:"files"`
	// Opaque cursor for the next page. Omitted on the final page.
	NextCursor string `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceSeenList) MarshalJSON() ([]byte, error) {
	type wire SourceSeenList
	value := wire(v)
	if value.Files == nil {
		value.Files = []SourceSeenFile{}
	}
	return literaljson.Marshal(value)
}

// SourceStepBriefingScope
type SourceStepBriefingScope struct {
	Kind     SourceStepBriefingScopeKind `json:"kind"`
	BranchID string                      `json:"branch_id,omitempty"`
	RootIds  []string                    `json:"root_ids"`
	FileID   string                      `json:"file_id,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceStepBriefingScope) MarshalJSON() ([]byte, error) {
	type wire SourceStepBriefingScope
	value := wire(v)
	if value.RootIds == nil {
		value.RootIds = []string{}
	}
	return literaljson.Marshal(value)
}

// SourceStepBriefingTarget
type SourceStepBriefingTarget struct {
	Kind      string `json:"kind"`
	TargetKey string `json:"target_key"`
	// Frozen scope and membership identity; never the result identity.
	ScopeFingerprint string                  `json:"scope_fingerprint"`
	Scope            SourceStepBriefingScope `json:"scope"`
	// Exact ordered membership; required for outside targets.
	EffectIds []string `json:"effect_ids,omitempty"`
}

// SourceStorage
type SourceStorage struct {
	Inventory SourceInventoryState `json:"inventory"`
	Storage   StorageUsageReport   `json:"storage"`
}

// SourceSymbol One declaration in document order for in-file navigation.
type SourceSymbol struct {
	Name string           `json:"name"`
	Kind SourceSymbolKind `json:"kind"`
	// 1-based line of the declaration
	Line int `json:"line"`
}

// SourceSymbolsResponse Per-file outline for symbol navigation. Unknown languages return an
// empty list with 200 — never an error. Capped at 2 000 symbols.
type SourceSymbolsResponse struct {
	// Editable source revision analyzed; empty when the source is not editable.
	SHA256  string         `json:"sha256"`
	Symbols []SourceSymbol `json:"symbols"`
	// True when the listing stopped at the 2 000 symbol cap
	Truncated bool `json:"truncated"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceSymbolsResponse) MarshalJSON() ([]byte, error) {
	type wire SourceSymbolsResponse
	value := wire(v)
	if value.Symbols == nil {
		value.Symbols = []SourceSymbol{}
	}
	return literaljson.Marshal(value)
}

// SourceTip What a file ends at. A deletion is an outcome, not a missing one: state
// absent carries no sha256, so a deleted file stays addressable.
type SourceTip struct {
	State SourceTipState `json:"state"`
	// Content hash. Present only when state is content.
	Sha256 string `json:"sha256,omitempty"`
}

// SourceTreeAddress
type SourceTreeAddress struct {
	// Worker workspace key for addresses inside a private worker workspace. Omit for project and outside locations.
	WorkspaceKey string `json:"workspace_key,omitempty"`
	RootID       string `json:"root_id"`
	Path         string `json:"path"`
}

// SourceTreeAncestor
type SourceTreeAncestor struct {
	Row   SourceTreeRow `json:"row"`
	Index int64         `json:"index"`
	End   int64         `json:"end"`
}

// SourceTreeDisclose
type SourceTreeDisclose struct {
	Kind string `json:"kind"`
	// Ordered disclosure changes applied as one intent revision.
	Disclosures []SourceTreeDisclosure `json:"disclosures"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceTreeDisclose) MarshalJSON() ([]byte, error) {
	type wire SourceTreeDisclose
	value := wire(v)
	if value.Disclosures == nil {
		value.Disclosures = []SourceTreeDisclosure{}
	}
	return literaljson.Marshal(value)
}

// SourceTreeDisclosure
type SourceTreeDisclosure struct {
	Address   SourceTreeAddress `json:"address"`
	Open      bool              `json:"open"`
	Recursive bool              `json:"recursive"`
}

// SourceTreeFrame
type SourceTreeFrame struct {
	Kind               string `json:"kind"`
	ViewID             string `json:"view_id"`
	IntentRevision     string `json:"intent_revision"`
	ProjectionRevision string `json:"projection_revision"`
	// Ordered section boundaries for this frame's revision, in host row coordinates.
	Sections []SourceTreeSection `json:"sections"`
	// True when refreshing the chat family's worker workspaces failed; cleared on the next successful refresh.
	WorkersUnavailable bool             `json:"workers_unavailable,omitempty"`
	Extent             SourceViewExtent `json:"extent"`
	Span               SourceViewSpan   `json:"span"`
	// Resolved anchor plus offset before subtracting before, in this snapshot. Present on anchored reads, including when leading context is clamped at the beginning.
	Target *int64 `json:"target,omitempty"`
	// Reusable prefix proof for this frame. May be absent for review projections.
	Prefix *SourceTreeFramePrefix `json:"prefix,omitempty"`
	// Largest supplied prefix proven unchanged in this snapshot. Cached rows below end retain their positions; ancestor bounds beyond end require fresh context.
	RetainedPrefix *SourceTreeFramePrefix `json:"retained_prefix,omitempty"`
	Anchor         SourceTreeAddress      `json:"anchor"`
	Rows           []SourceTreeRow        `json:"rows"`
	// Complete root-first ancestor chain for the frame's first row.
	Ancestors []SourceTreeAncestor `json:"ancestors"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceTreeFrame) MarshalJSON() ([]byte, error) {
	type wire SourceTreeFrame
	value := wire(v)
	if value.Sections == nil {
		value.Sections = []SourceTreeSection{}
	}
	if value.Rows == nil {
		value.Rows = []SourceTreeRow{}
	}
	if value.Ancestors == nil {
		value.Ancestors = []SourceTreeAncestor{}
	}
	return literaljson.Marshal(value)
}

// SourceTreeFramePrefix
type SourceTreeFramePrefix struct {
	// Exclusive end of the validated row prefix.
	End int64 `json:"end"`
	// Opaque fingerprint of the intent, root order, and preceding tree rows.
	Fingerprint string `json:"fingerprint"`
}

// SourceTreeIntent
type SourceTreeIntent struct {
	Disclosures []SourceTreeDisclosure `json:"disclosures,omitempty"`
	Review      *SourceTreeReviewScope `json:"review,omitempty"`
	// Chat whose outside locations are shown. Omit for project folders only.
	ChatID string `json:"chat_id,omitempty"`
	// Include the selected chat family's private worker workspaces in the tree.
	IncludeWorkers bool `json:"include_workers,omitempty"`
}

// SourceTreeLocation
type SourceTreeLocation struct {
	Kind               string `json:"kind"`
	ViewID             string `json:"view_id"`
	ProjectionRevision string `json:"projection_revision"`
	Index              int64  `json:"index"`
	// Directory facts on this path are not ready; reveal the path to request them and retry after the projection changes.
	Pending bool              `json:"pending"`
	Visible bool              `json:"visible"`
	Address SourceTreeAddress `json:"address"`
}

// SourceTreeReveal
type SourceTreeReveal struct {
	Kind    string            `json:"kind"`
	Address SourceTreeAddress `json:"address"`
}

// SourceTreeReview
type SourceTreeReview struct {
	Kind  string                 `json:"kind"`
	Scope *SourceTreeReviewScope `json:"scope,omitempty"`
}

// SourceTreeReviewScope
type SourceTreeReviewScope struct {
	Baseline      string `json:"baseline"`
	MarkUserEdits *bool  `json:"mark_user_edits,omitempty"`
}

// SourceTreeRow
type SourceTreeRow struct {
	Address SourceTreeAddress `json:"address"`
	Name    string            `json:"name"`
	// unavailable stands for the contents of a folder that cannot be listed right now and has no known entries.
	Kind     string `json:"kind"`
	Depth    int    `json:"depth"`
	Expanded bool   `json:"expanded"`
	Symlink  bool   `json:"symlink,omitempty"`
	Deleted  bool   `json:"deleted,omitempty"`
	FileID   string `json:"file_id,omitempty"`
	// Worker workspace key for kind: workspace rows.
	WorkspaceKey   string               `json:"workspace_key,omitempty"`
	WorkspaceState WorkerWorkspaceState `json:"workspace_state,omitempty"`
	// Current opaque incarnation token for a ready workspace row.
	Incarnation   string                        `json:"incarnation,omitempty"`
	ChangeSummary *WorkerWorkspaceChangeSummary `json:"change_summary,omitempty"`
	// True when structured change marks could not be computed for a disclosed workspace.
	ChangesUnavailable bool                      `json:"changes_unavailable,omitempty"`
	WorkerChange       WorkerWorkspaceChangeKind `json:"worker_change,omitempty"`
	// Previous root-relative path when worker_change is renamed and known.
	RenamedFrom string `json:"renamed_from,omitempty"`
	// True on ancestor directories inside a worker workspace that contain changed files.
	ContainsChanges bool `json:"contains_changes,omitempty"`
}

// SourceTreeSearchMatch
type SourceTreeSearchMatch struct {
	Address SourceTreeAddress `json:"address"`
	Index   int64             `json:"index"`
	From    int               `json:"from"`
	To      int               `json:"to"`
}

// SourceTreeSearchPage
type SourceTreeSearchPage struct {
	Kind               string                  `json:"kind"`
	ViewID             string                  `json:"view_id"`
	ProjectionRevision string                  `json:"projection_revision"`
	NextCursor         string                  `json:"next_cursor"`
	Complete           bool                    `json:"complete"`
	Matches            []SourceTreeSearchMatch `json:"matches"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceTreeSearchPage) MarshalJSON() ([]byte, error) {
	type wire SourceTreeSearchPage
	value := wire(v)
	if value.Matches == nil {
		value.Matches = []SourceTreeSearchMatch{}
	}
	return literaljson.Marshal(value)
}

// SourceTreeSection
type SourceTreeSection struct {
	Kind SourceTreeSectionKind `json:"kind"`
	// Host row index where this section begins.
	Start int64 `json:"start"`
}

// SourceTreeSelectChat
type SourceTreeSelectChat struct {
	Kind string `json:"kind"`
	// Chat whose outside locations are shown. Omit for project folders only.
	ChatID string `json:"chat_id,omitempty"`
	// Saved open folders for the selected chat, applied only to folders without a rule in this view.
	Disclosures []SourceTreeDisclosure `json:"disclosures,omitempty"`
}

// SourceTreeToggle
type SourceTreeToggle struct {
	Kind    string            `json:"kind"`
	Address SourceTreeAddress `json:"address"`
	// When the folder is open, collapse its descendants and leave it open. A closed folder opens normally.
	CollapseDescendants bool `json:"collapse_descendants,omitempty"`
}

// SourceTreeView
type SourceTreeView struct {
	Kind               string             `json:"kind"`
	ID                 string             `json:"id"`
	IntentRevision     string             `json:"intent_revision"`
	ProjectionRevision string             `json:"projection_revision"`
	State              SourceViewState    `json:"state"`
	Extent             SourceViewExtent   `json:"extent"`
	ExpiresAt          time.Time          `json:"expires_at"`
	Failure            *SourceViewFailure `json:"failure,omitempty"`
	WorkspaceID        string             `json:"workspace_id"`
	Intent             SourceTreeIntent   `json:"intent"`
	Roots              []ProjectRoot      `json:"roots"`
	// The view's chat's visible locations outside the project, in tree order after the roots. Each is also a tree root whose id is the location id.
	OutsideLocations []SourceChatLocation `json:"outside_locations"`
	// The view's chat family's visible worker workspaces, in tree order after outside locations. Populated when include_workers is enabled on the tree intent.
	WorkerWorkspaces []WorkerWorkspaceDescriptor `json:"worker_workspaces,omitempty"`
	// True when refreshing the chat family's worker workspaces failed; cleared on the next successful refresh.
	WorkersUnavailable bool `json:"workers_unavailable,omitempty"`
	// Directory reads still pending for this view.
	LoadingDirectories int `json:"loading_directories"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceTreeView) MarshalJSON() ([]byte, error) {
	type wire SourceTreeView
	value := wire(v)
	if value.Roots == nil {
		value.Roots = []ProjectRoot{}
	}
	if value.OutsideLocations == nil {
		value.OutsideLocations = []SourceChatLocation{}
	}
	return literaljson.Marshal(value)
}

// SourceTreeViewCreate
type SourceTreeViewCreate struct {
	Kind        string `json:"kind"`
	OperationID string `json:"operation_id"`
	// Stable window identity shared with editor requests; grants no authority.
	ClientID  string `json:"client_id"`
	SessionID string `json:"session_id,omitempty"`
	// Person-selected checkout UUIDs overriding repository roots for this tree view.
	WorktreeIds []string         `json:"worktree_ids,omitempty"`
	WorkspaceID string           `json:"workspace_id"`
	Intent      SourceTreeIntent `json:"intent"`
}

// SourceTreeViewUpdate
type SourceTreeViewUpdate struct {
	Kind                   string `json:"kind"`
	OperationID            string `json:"operation_id"`
	ExpectedIntentRevision string `json:"expected_intent_revision"`
	// Resolve a toggle against the displayed presentation while preserving current disclosure intent. A presentation this view no longer presents answers source_view_revision_changed.
	BasePresentationID string            `json:"base_presentation_id,omitempty"`
	Command            SourceTreeCommand `json:"command"`
}

// SourceVersionRestoreRequest
type SourceVersionRestoreRequest struct {
	// Idempotency key for this restore attempt.
	OperationID string `json:"operation_id"`
	// Logical file identity shown by the version picker.
	FileID string `json:"file_id"`
	// Attached project root that contains the working-file target.
	RootID string `json:"root_id"`
	// Current root-relative working-file path. Historical renames do not move it.
	Path string    `json:"path"`
	Base SourceTip `json:"base"`
}

// SourceVersionRestoreResponse
type SourceVersionRestoreResponse struct {
	// Immutable retained version selected by the user.
	VersionID string `json:"version_id"`
	// Exact pre-restore state for one-click Undo, when the logical file already had a primary-workspace head.
	PreviousVersionID string         `json:"previous_version_id,omitempty"`
	FileID            string         `json:"file_id"`
	RootID            string         `json:"root_id"`
	Path              string         `json:"path"`
	State             SourceTipState `json:"state"`
	// Exact restored-byte hash when state is content.
	Sha256 string `json:"sha256,omitempty"`
	// False when the selected state already matched the working file.
	Changed bool `json:"changed"`
}

// SourceViewEvent
type SourceViewEvent struct {
	ViewID             string         `json:"view_id"`
	Kind               SourceViewKind `json:"kind"`
	IntentRevision     string         `json:"intent_revision"`
	ProjectionRevision string         `json:"projection_revision"`
	Invalidated        bool           `json:"invalidated"`
	Terminal           bool           `json:"terminal"`
}

// SourceViewExtent
type SourceViewExtent struct {
	Rows     int64 `json:"rows"`
	Complete bool  `json:"complete"`
}

// SourceViewFailure
type SourceViewFailure struct {
	Code    SourceViewFailureCode `json:"code"`
	Message string                `json:"message"`
}

// SourceViewSpan
type SourceViewSpan struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

// SourceViewportInterest Replaceable viewport demand in one immutable presentation. Visible rows precede symmetric nearby preparation; direction breaks ties. This resource is ephemeral and does not change disclosure intent or extent.
type SourceViewportInterest struct {
	PresentationID string `json:"presentation_id"`
	Sequence       int64  `json:"sequence"`
	Start          int64  `json:"start"`
	// Exclusive; greater than start.
	End       int64 `json:"end"`
	Direction int   `json:"direction"`
}

// SourceWalkEffect
type SourceWalkEffect struct {
	ID              string  `json:"id"`
	ProjectID       string  `json:"project_id"`
	OperationID     string  `json:"operation_id"`
	FileID          string  `json:"file_id"`
	BeforeVersionID *string `json:"before_version_id,omitempty"`
	AfterVersionID  string  `json:"after_version_id"`
	// Which kind of tree this effect landed in. A worker effect names its overlay through worker_id; the project's own tree is the default.
	WorkspaceKind SourceWorkspaceKind `json:"workspace_kind"`
	RootID        string              `json:"root_id"`
	Path          string              `json:"path"`
	FromRootID    *string             `json:"from_root_id,omitempty"`
	FromPath      *string             `json:"from_path,omitempty"`
	EntryKind     string              `json:"entry_kind"`
	Op            SourceChangeOp      `json:"op"`
	Origin        SourceChangeOrigin  `json:"origin"`
	SessionID     *string             `json:"session_id,omitempty"`
	WorkerID      *string             `json:"worker_id,omitempty"`
	Turn          int                 `json:"turn"`
	ToolCallID    *string             `json:"tool_call_id,omitempty"`
	// Tool that caused the source effect, when invoked through the tool plane
	ToolName *string `json:"tool_name,omitempty"`
	// Shared by every effect one observation batch or one batch write recorded together; omitted for a single write.
	BatchID        *string `json:"batch_id,omitempty"`
	Ordinal        int64   `json:"ordinal"`
	Cause          string  `json:"cause"`
	CaptureQuality string  `json:"capture_quality"`
	ActorLabel     *string `json:"actor_label,omitempty"`
	// Id of the entry in the response's git_changes list this effect's operation traced its changes to; omitted for operations with no git cause.
	GitChangeID *string `json:"git_change_id,omitempty"`
	// Id of the entry in the response's commands list whose window was open when this effect was observed; omitted for operations no window covered.
	CommandID    *string             `json:"command_id,omitempty"`
	ObservedAt   time.Time           `json:"observed_at"`
	Contributors []SourceContributor `json:"contributors"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceWalkEffect) MarshalJSON() ([]byte, error) {
	type wire SourceWalkEffect
	value := wire(v)
	if value.Contributors == nil {
		value.Contributors = []SourceContributor{}
	}
	return literaljson.Marshal(value)
}

// SourceWalkFile
type SourceWalkFile struct {
	Commit                *SourceCommitComparison `json:"commit,omitempty"`
	FileID                string                  `json:"file_id"`
	RootID                string                  `json:"root_id"`
	Path                  string                  `json:"path"`
	LastAt                *time.Time              `json:"last_at,omitempty"`
	ChangedSincePresented bool                    `json:"changed_since_presented"`
	// Agent effects not yet completed by a file presentation; human edits never clear this count.
	UnpresentedAgentEffects int64     `json:"unpresented_agent_effects"`
	PresentationEffectID    string    `json:"presentation_effect_id,omitempty"`
	PresentationOrdinal     int64     `json:"presentation_ordinal,omitempty"`
	Tip                     SourceTip `json:"tip"`
	// Whether the tip's bytes equal what HEAD holds at this path, by derived git blob object id. Unknown whenever the lens, the repository, or the captured bytes cannot answer.
	HeadMatch SourceHeadMatch    `json:"head_match"`
	Effects   []SourceWalkEffect `json:"effects"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceWalkFile) MarshalJSON() ([]byte, error) {
	type wire SourceWalkFile
	value := wire(v)
	if value.Effects == nil {
		value.Effects = []SourceWalkEffect{}
	}
	return literaljson.Marshal(value)
}

// SourceWalkResponse
type SourceWalkResponse struct {
	// The baseline this page answered, in the request's grammar. A
	// chat-relative `turn:{session_id}` comes back as
	// `turn:{session_id},{n}` naming the turn it read; a chat with no
	// user turn yet answers `turn:{session_id},0` and lists nothing.
	// Send it back for later pages and address per-file comparisons with
	// it, so every read describes the same range.
	Baseline string `json:"baseline"`
	// Opaque cursor for the next page. Omitted on the final page.
	NextCursor  string             `json:"next_cursor,omitempty"`
	CommitRoots []SourceCommitRoot `json:"commit_roots,omitempty"`
	Turns       []SourceWalkTurn   `json:"turns"`
	Files       []SourceWalkFile   `json:"files"`
	// Movements selected by the same baseline and ordinal page as file
	// effects, including commits with no working-file changes, newest first.
	// Also includes movements referenced by this page's effects through
	// git_change_id; those references do not advance the page cursor.
	GitChanges []SourceGitChange `json:"git_changes"`
	// Every command observation window an effect on this page references
	// by command_id, and every window in the page's span that left a
	// folder uncompared, newest first. A window that observed nothing and
	// compared every folder has no row, so there is no bare command to list.
	Commands []SourceCommandWindow `json:"commands"`
	// Explanation target for each step on this page, keyed by the step's rail key (an effect id, git:<change id>, command:<window id> or outside:<first effect id>). Den reads targets from here rather than inventing them.
	BriefingTargets map[string]SourceStepBriefingTarget `json:"briefing_targets,omitempty"`
	// Stored briefings for this page's targets; passive reads never start one.
	Briefings []BriefingSnapshot `json:"briefings,omitempty"`
	// The project's briefing epoch, so a missed reset is noticed.
	BriefingEpoch string `json:"briefing_epoch,omitempty"`
	// False when the project root is not a git checkout
	CommitAvailable bool `json:"commit_available"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceWalkResponse) MarshalJSON() ([]byte, error) {
	type wire SourceWalkResponse
	value := wire(v)
	if value.Turns == nil {
		value.Turns = []SourceWalkTurn{}
	}
	if value.Files == nil {
		value.Files = []SourceWalkFile{}
	}
	if value.GitChanges == nil {
		value.GitChanges = []SourceGitChange{}
	}
	if value.Commands == nil {
		value.Commands = []SourceCommandWindow{}
	}
	return literaljson.Marshal(value)
}

// SourceWalkSummary
type SourceWalkSummary struct {
	Turns []SourceWalkTurnSummary `json:"turns"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceWalkSummary) MarshalJSON() ([]byte, error) {
	type wire SourceWalkSummary
	value := wire(v)
	if value.Turns == nil {
		value.Turns = []SourceWalkTurnSummary{}
	}
	return literaljson.Marshal(value)
}

// SourceWalkTurn The opening user message and complete-transcript ordinal for a recorded turn.
type SourceWalkTurn struct {
	SessionID string `json:"session_id"`
	Turn      int    `json:"turn"`
	MessageID string `json:"message_id"`
	// A short excerpt of the opening user message.
	Prompt     string    `json:"prompt"`
	ObservedAt time.Time `json:"observed_at"`
}

// SourceWalkTurnSummary
type SourceWalkTurnSummary struct {
	MessageID string `json:"message_id"`
	// Permanent turn ordinal this message opened, as the turn baseline spells it.
	Turn  int `json:"turn"`
	Steps int `json:"steps"`
	Items int `json:"items"`
}

// SourceWatchCoverage
type SourceWatchCoverage struct {
	State SourceWatchState `json:"state"`
	// One root registration observes every descendant.
	Recursive bool `json:"recursive"`
	// Lazy boundary roots intentionally refreshed on demand, distinct from failed watcher registrations.
	PolicyUnwatched int `json:"policy_unwatched,omitempty"`
	// Directories a per-directory watcher could not register.
	UnwatchedDirectories int `json:"unwatched_directories"`
	// The kernel refused the latest registration because the per-user watch limit is reached (`fs.inotify.max_user_watches` on Linux); unwatched directories recover once the limit is raised or watches free up.
	WatchLimitReached bool `json:"watch_limit_reached,omitempty"`
}

// SourceWindowBoundary One folder a partial observation did not enter.
type SourceWindowBoundary struct {
	// Slash-separated, relative to the covered folder; "." is the folder itself.
	Path   string                     `json:"path"`
	Reason SourceWindowBoundaryReason `json:"reason"`
}

// SourceWindowFolderCoverage How much of one folder the window compared. root_id is an attached
// root, with an empty path for its whole tree, or the project's outside
// namespace, where path is the folder's host path without its leading
// slash and an empty path stands for every host folder beyond the
// project. Partial and not observed never mean no changes.
type SourceWindowFolderCoverage struct {
	RootID   string               `json:"root_id"`
	Path     string               `json:"path"`
	Coverage SourceWindowCoverage `json:"coverage"`
	// Why nothing can be said about the folder; present only when not observed.
	Reason *SourceWindowGapReason `json:"reason,omitempty"`
	// The folders a partial observation did not enter; empty otherwise.
	Boundaries []SourceWindowBoundary `json:"boundaries,omitempty"`
	// Boundaries past the listed ones; zero when the list is whole.
	OmittedBoundaries int `json:"omitted_boundaries,omitempty"`
}

// SourceWorkspace
type SourceWorkspace struct {
	// Identity derived from the project's resolved physical roots.
	WorkspaceID string `json:"workspace_id"`
	// True when the requested chat's worktree substitutes the project's roots, so reads and retained views of this workspace must carry that chat's id. False when the project's own checkout answers, and every chat resolving to this workspace_id shares it without one.
	SessionScoped bool `json:"session_scoped"`
	// Ordered physical roots used by every Files read and path action.
	Roots []SourceWorkspaceRoot `json:"roots"`
	// The project's namespace for files beyond every root. Source history addresses those files by this root id and their host path without its leading slash.
	OutsideRootID string `json:"outside_root_id"`
	// The ledger's pass over the tree. Outside edits to tracked files reach history by path before it completes; untracked files enter history when the pass, or an open command window, admits them.
	Inventory SourceInventoryState `json:"inventory"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v SourceWorkspace) MarshalJSON() ([]byte, error) {
	type wire SourceWorkspace
	value := wire(v)
	if value.Roots == nil {
		value.Roots = []SourceWorkspaceRoot{}
	}
	return literaljson.Marshal(value)
}

// SourceWorkspaceRoot
type SourceWorkspaceRoot struct {
	// Durable source branch for this root; omitted for the primary tree. Roots unaffected by a worktree binding retain their primary branch.
	BranchID string `json:"branch_id,omitempty"`
	// Repository identifier when this root belongs to a Git repository.
	RepoID string `json:"repo_id,omitempty"`
	// Verified checkout UUID supplying this root when resolved from a Git repository.
	WorktreeID string `json:"worktree_id,omitempty"`
	// Stable attached-root identity.
	ID string `json:"id"`
	// Absolute physical path for this root in the resolved workspace.
	Path  string              `json:"path"`
	Watch SourceWatchCoverage `json:"watch"`
}

// StandingWatch
type StandingWatch struct {
	WatchID          string              `json:"watch_id"`
	ProjectID        string              `json:"project_id"`
	OwnerPersonID    string              `json:"owner_person_id"`
	Name             string              `json:"name"`
	Prompt           string              `json:"prompt"`
	Conditions       []WatchCondition    `json:"conditions"`
	ConditionSummary string              `json:"condition_summary"`
	Gate             *WatchGate          `json:"gate,omitempty"`
	MinGapMinutes    int                 `json:"min_gap_minutes"`
	Target           StandingWatchTarget `json:"target"`
	// A registered workflow id, optionally pinned as id@version, or the DefaultWorkflowId value for the chat's default workflow.
	WorkflowID string `json:"workflow_id"`
	// Model override. An empty value uses the project model when the watch runs.
	ModelID              string `json:"model_id"`
	RunSpendLimitNanoUsd int64  `json:"run_spend_limit_nano_usd"`
	AllowUnpriced        bool   `json:"allow_unpriced"`
	// UTC instant when the current run allowance resets.
	DailyResetAt time.Time            `json:"daily_reset_at,omitempty"`
	DailyRunCap  int                  `json:"daily_run_cap"`
	TimeZone     string               `json:"time_zone"`
	State        string               `json:"state"`
	StateReason  *string              `json:"state_reason,omitempty"`
	KeptFrom     *StandingWatchOrigin `json:"kept_from,omitempty"`
	NextRunAt    *time.Time           `json:"next_run_at,omitempty"`
	LastOutcome  string               `json:"last_outcome,omitempty"`
	ActiveRun    *WatchRun            `json:"active_run,omitempty"`
	RecentRuns   []WatchRun           `json:"recent_runs,omitempty"`
	Revision     int                  `json:"revision"`
	CreatedAt    time.Time            `json:"created_at"`
	UpdatedAt    time.Time            `json:"updated_at"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v StandingWatch) MarshalJSON() ([]byte, error) {
	type wire StandingWatch
	value := wire(v)
	if value.Conditions == nil {
		value.Conditions = []WatchCondition{}
	}
	return literaljson.Marshal(value)
}

// StandingWatchOrigin
type StandingWatchOrigin struct {
	SessionID string `json:"session_id"`
	Handle    string `json:"handle"`
}

// StandingWatchRevisionRequest
type StandingWatchRevisionRequest struct {
	Revision int `json:"revision"`
}

// StandingWatchTarget
type StandingWatchTarget struct {
	Kind      StandingWatchTargetKind `json:"kind"`
	SessionID string                  `json:"session_id,omitempty"`
}

// StartWorkflowRunRequest
type StartWorkflowRunRequest struct {
	// Bind or upgrade the session mode at admission.
	Mode *SessionMode `json:"mode,omitempty"`
	// Stable client mutation identity. An exact retry returns the original run; reusing this id with different input is rejected with 409 idempotency_conflict.
	OperationID     string `json:"operation_id"`
	WorkflowID      string `json:"workflow_id"`
	WorkflowVersion string `json:"workflow_version"`
	// Preset declared by the selected workflow version; its parameters apply before explicit parameters. An unknown preset is rejected.
	PresetID string `json:"preset_id,omitempty"`
	// Explicit request attached to this workflow start. When omitted or blank, the manifest default is used or its open question is presented.
	Request string `json:"request,omitempty"`
	// Values for parameters declared by the selected workflow. Unknown names and invalid values are rejected.
	Parameters map[string]string `json:"parameters,omitempty"`
	// Project-relative path under the overlay blueprints/ directory
	BlueprintPath  string `json:"blueprint_path,omitempty"`
	BlueprintTitle string `json:"blueprint_title,omitempty"`
	// Active run the human reviewed when replacing a non-ambient lineage.
	ReplaceRunID string `json:"replace_run_id,omitempty"`
	// Revision displayed with replace_run_id.
	ExpectedRevision int64 `json:"expected_revision,omitempty"`
}

// StorageUsageLane
type StorageUsageLane struct {
	Lane      string `json:"lane"`
	Scope     string `json:"scope"`
	UsedBytes int64  `json:"used_bytes"`
}

// StorageUsageReport Retained-content usage, measured per lane.
type StorageUsageReport struct {
	Lanes []StorageUsageLane `json:"lanes"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v StorageUsageReport) MarshalJSON() ([]byte, error) {
	type wire StorageUsageReport
	value := wire(v)
	if value.Lanes == nil {
		value.Lanes = []StorageUsageLane{}
	}
	return literaljson.Marshal(value)
}

// SubmitEditorDocumentUpdateRequest
type SubmitEditorDocumentUpdateRequest struct {
	// Focused chat when this change was authored; omitted when unaffiliated. The host records the chat's turn at acceptance and drops a chat it cannot place instead of refusing the change.
	SessionID   string `json:"session_id,omitempty"`
	ClientID    string `json:"client_id"`
	ReplicaID   uint32 `json:"replica_id"`
	Epoch       int64  `json:"epoch"`
	OperationID string `json:"operation_id"`
	Update      []byte `json:"update"`
	BaseSHA256  string `json:"base_sha256,omitempty"`
	StateVector []byte `json:"state_vector,omitempty"`
}

// SyncEditorDocumentRequest
type SyncEditorDocumentRequest struct {
	ClientID    string `json:"client_id"`
	Incarnation string `json:"incarnation"`
	Epoch       int64  `json:"epoch"`
	BaseSHA256  string `json:"base_sha256,omitempty"`
	StateVector []byte `json:"state_vector,omitempty"`
}

// TaskScope Job metadata describing one worker dispatch. Paths are optional focus
// guidance and never an access, mutation, or promotion boundary.
// A stacked overlay starts from another worker's pending changes.
// It rebases when its parent lands and becomes orphaned when its
// parent is rejected.
type TaskScope struct {
	Mode TaskScopeMode `json:"mode,omitempty"`
	// Optional repo-relative focus globs
	Paths []string `json:"paths,omitempty"`
	// On a stored task, the job ID of the parent write overlay.
	// An empty value selects the primary workspace. To stack a new task,
	// pass the parent round's result_handle in the task tool's scope.
	// The result must belong to this session and its merge must still
	// be in flight.
	BaseOverlayID string `json:"base_overlay_id,omitempty"`
}

// TextComparisonSource
type TextComparisonSource struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
	// Null means the file is absent; an empty string is a present empty file.
	Before *string `json:"before"`
	// Null means the file is absent; an empty string is a present empty file.
	After *string `json:"after"`
}

// ThinkingBudgetRange
type ThinkingBudgetRange struct {
	Min int `json:"min"`
	Max int `json:"max,omitempty"`
}

// ThinkingCapabilities Native thinking controls resolved by the host from provider configuration, model discovery, and model-family rules, constrained by transport support.
type ThinkingCapabilities struct {
	State         ThinkingCapabilityState `json:"state"`
	Efforts       []string                `json:"efforts,omitempty"`
	CanEnable     bool                    `json:"can_enable,omitempty"`
	CanDisable    bool                    `json:"can_disable,omitempty"`
	Budget        *ThinkingBudgetRange    `json:"budget,omitempty"`
	DefaultEffort string                  `json:"default_effort,omitempty"`
	Source        string                  `json:"source,omitempty"`
}

// ThinkingOverride Fixed requires exactly one native effort, enabled flag, or token budget. Application carries no controls and explicitly restores application behavior.
type ThinkingOverride struct {
	ProviderID   string       `json:"provider_id"`
	Model        string       `json:"model"`
	Mode         ThinkingMode `json:"mode"`
	Effort       string       `json:"effort,omitempty"`
	Enabled      *bool        `json:"enabled,omitempty"`
	BudgetTokens *int         `json:"budget_tokens,omitempty"`
}

// TokenTotals
type TokenTotals struct {
	// Reported cache-read input tokens, included in prompt.
	CacheRead int `json:"cache_read,omitempty"`
	// Reported cache-write input tokens, included in prompt.
	CacheWrite int `json:"cache_write,omitempty"`
	Prompt     int `json:"prompt"`
	Completion int `json:"completion"`
}

// ToolActivityBriefingMember
type ToolActivityBriefingMember struct {
	ProgramID  string `json:"program_id"`
	ActivityID string `json:"activity_id"`
}

// ToolActivityBriefingTarget
type ToolActivityBriefingTarget struct {
	SessionID string `json:"session_id"`
	// Host-issued activity ids, in order.
	Members          []ToolActivityBriefingMember `json:"members,omitempty"`
	ToolCallIds      []string                     `json:"tool_call_ids"`
	ActivityRevision string                       `json:"activity_revision,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ToolActivityBriefingTarget) MarshalJSON() ([]byte, error) {
	type wire ToolActivityBriefingTarget
	value := wire(v)
	if value.ToolCallIds == nil {
		value.ToolCallIds = []string{}
	}
	return literaljson.Marshal(value)
}

// ToolApprovalPayload
type ToolApprovalPayload struct {
	ToolCallID             string               `json:"tool_call_id,omitempty"`
	Plan                   ApprovalPlan         `json:"plan"`
	AIRationale            string               `json:"ai_rationale,omitempty"`
	AIRationalePending     bool                 `json:"ai_rationale_pending,omitempty"`
	AIRationaleEvidenceRef *BriefingEvidenceRef `json:"ai_rationale_evidence_ref,omitempty"`
	JoinedCount            int                  `json:"joined_count,omitempty"`
	JoinedToolCallIDs      []string             `json:"joined_tool_call_ids,omitempty"`
	// Live presentation override for an open card. Raised when joiners escalate via MaxConsequence; mint-time plan.presentation is unchanged.
	ConsequenceBand ConsequenceBand `json:"consequence_band,omitempty"`
	// Host-authored consequence line id paired with consequence_band when the live band is high_risk. Prefer over plan.presentation when set.
	ConsequenceCode ConsequenceCode `json:"consequence_code,omitempty"`
	Repeat          *ApprovalRepeat `json:"repeat,omitempty"`
}

// ToolCall
type ToolCall struct {
	Name    string                `json:"name"`
	ID      string                `json:"id"`
	Args    map[string]any        `json:"args"`
	ArgsRef *ChatContentReference `json:"args_ref,omitempty"`
	// Host-prepared card subtitle from the tool presentation catalog.
	DisplayTitle string `json:"display_title,omitempty"`
	// Provider's own tool-call token, retained only for AI providers that key server-side state on it. Never identity; empty when the provider emits no usable token.
	WireID string `json:"wire_id,omitempty"`
	// True when the provider stream ended at the completion token cap mid-arguments — args never parsed.
	ArgsTruncated bool `json:"args_truncated,omitempty"`
	// True when the provider finished normally but emitted invalid JSON arguments — args never parsed and nothing reached the tool.
	ArgsMalformed bool `json:"args_malformed,omitempty"`
	// Provider-specific tool-call metadata required on replay.
	ExtraContent map[string]any `json:"extra_content,omitempty"`
	// Card for the call before its result arrives; projected on read, never stored.
	Action *ActionDescriptor `json:"action,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ToolCall) MarshalJSON() ([]byte, error) {
	type wire ToolCall
	value := wire(v)
	if value.Args == nil {
		value.Args = map[string]any{}
	}
	return literaljson.Marshal(value)
}

// ToolCompletion A call's lifecycle outcome as its producer states it. State `parked` with resource_kind `wait` means the call ended its turn on the session's wait lease (resource_id): a `wait` call, or a `command` call whose program keeps running while it waits. The lease's awaiting_wake activity carries the call's tool_call_id; when that activity closes, the wait has ended and the call's outcome arrives in a later message.
type ToolCompletion struct {
	Operation    string `json:"operation"`
	State        string `json:"state"`
	ResourceKind string `json:"resource_kind,omitempty"`
	ResourceID   string `json:"resource_id,omitempty"`
	ResultHandle string `json:"result_handle,omitempty"`
	// What a parked call waits on: the wait's stated reason, or the statement a parked command's program waits at (`sleep 30`, `wait %1`). Present only with state parked.
	Reason string `json:"reason,omitempty"`
}

// ToolDescriptor
type ToolDescriptor struct {
	DriverID string `json:"driver_id"`
	Name     string `json:"name"`
	Version  string `json:"version,omitempty"`
}

// ToolFeedback
type ToolFeedback struct {
	Code    string           `json:"code"`
	Details map[string]any   `json:"details,omitempty"`
	Subject *FeedbackSubject `json:"subject,omitempty"`
}

// ToolProcessHandle A background handle the tool returned instead of an exit. The calling agent polls it with command_output and can sleep on it with wait(conditions=[{"kind":"process_done"}]); Den binds its chicklet to the session process mirror through the handle.
type ToolProcessHandle struct {
	// Live background handle to poll, wait on, or stop.
	Handle string `json:"handle"`
	// The host's view when the result was written. It never flips on exit; the session process mirror reports that.
	Running           bool                               `json:"running"`
	TerminationReason BackgroundProcessTerminationReason `json:"termination_reason,omitempty"`
}

// ToolProgress Measured discovery work. Counts are observations, not a completion estimate.
type ToolProgress struct {
	CommandProgram *CommandProgramReceipt `json:"command_program,omitempty"`
	Phase          string                 `json:"phase"`
	FilesSearched  int                    `json:"files_searched"`
	FilesSkipped   int                    `json:"files_skipped"`
	Matches        int                    `json:"matches"`
}

// ToolResult
type ToolResult struct {
	Content      string                `json:"content"`
	ContentRef   *ChatContentReference `json:"content_ref,omitempty"`
	ToolArgsRef  *ChatContentReference `json:"tool_args_ref,omitempty"`
	DisplayTitle string                `json:"display_title,omitempty"`
	// Host-resolved readable target retained with the result and screened before title formatting. Exact routing identifiers remain in tool_args.
	DisplaySubject string             `json:"display_subject,omitempty"`
	Invocation     *InvocationReceipt `json:"invocation,omitempty"`
	// Host portable-program receipt. Its presence excludes legacy stdout fingerprinting; only explicitly confirmed delivered source mappings establish native source observations. Execution pins are not reads.
	CommandProgram *CommandProgramReceipt `json:"command_program,omitempty"`
	// Durable Python receipt ID stored at settlement. Present only when the receipt row was stored; absent when storing failed or for legacy executions.
	PythonReceiptID string `json:"python_receipt_id,omitempty"`
	// Name of the tool that produced this result. Carried on the result row so Den renders completed tool cards after the host replaces the assistant tool_calls batch on a reused row.
	Tool string `json:"tool,omitempty"`
	// ID of the tool call this result answers, anchoring search reveal to the originating tool chicklet.
	ToolCallID string `json:"tool_call_id,omitempty"`
	// Durable ID of the assistant row that issued this call.
	AssistantMessageID string `json:"assistant_message_id,omitempty"`
	// Immutable argument snapshot for the tool call.
	ToolArgs map[string]any    `json:"tool_args,omitempty"`
	Outcome  ToolResultOutcome `json:"outcome,omitempty"`
	// Guidance codes the host raised against this result, in raise order. A result carries every code raised, and the first is what card selection and quiet chrome bind to. Host-stamped as data by the producer that raised it; never parsed back out of `content`.
	Codes []string `json:"codes,omitempty"`
	// Structured facts for every raised guidance code, in the same order as codes. Agents branch on code and details, never on rendered content.
	Feedback []ToolFeedback `json:"feedback,omitempty"`
	// Card for a settled call that is not a command program; projected on read, never stored.
	Action *ActionDescriptor `json:"action,omitempty"`
	// Facts the tool's handler stated for its action card, such as what it found or the HTTP status it got. Stored with the result; never part of the model's tool result.
	CardFacts []ActionFact `json:"card_facts,omitempty"`
	// Quiet-chrome for Den verbose prefs. The host stamps the visibility the raised code's category, severity and emit channel declare in the policy vocabulary, or its approval outcome declares; a result with no code is `normal`. `benign` hides unless verbose; `normal` stays visible (worker_dispatch, SPEC_POSTURE, …).
	UiVisibility ToolResultUiVisibility `json:"ui_visibility,omitempty"`
	// Producer-stated worker dispatch identity.
	Dispatch *WorkerDispatch `json:"dispatch,omitempty"`
	// Producer-stated asynchronous or lifecycle completion fact.
	Completion *ToolCompletion `json:"completion,omitempty"`
	// Report accepted against this worker job's observations and policy.
	WorkerReport *WorkerReportAcceptance `json:"worker_report,omitempty"`
	// The applied record row that ended or parked the turn of this call. Absent when the turn goes on.
	TurnEffect *TurnEffect `json:"turn_effect,omitempty"`
	// Transcript reads carry one summary and reference per recorded file edit, in order, in place of the edits' text.
	FileEditPreviews  []FileEditPreview `json:"file_edit_previews,omitempty"`
	PromotionPreviews []FileEditPreview `json:"promotion_previews,omitempty"`
	// True when the call created, changed, moved or removed a file or folder, also when file_edits has no text change to show for it. Changes in the chat's scratch folder do not count, so file_edits can list one while this is false. Absent when the host did not record it; file_edits and file_edits_omitted are then the only sign, unless files_changed_unknown is set.
	FilesChanged *bool `json:"files_changed,omitempty"`
	// True when the call may have changed files and its own record of that is lost, such as after a stop of the host. Absent otherwise.
	FilesChangedUnknown bool `json:"files_changed_unknown,omitempty"`
	// Relations of the records database in which the call changed a record, such as plan. Absent when it changed none, and for a result stored before the host recorded it.
	RecordsChanged []string `json:"records_changed,omitempty"`
	// Workers that records of the call gave a round, one per round, in the order of the records. An entry says whether its round waits for other workers. Absent when it started none.
	WorkerStarts []WorkerDispatch `json:"worker_starts,omitempty"`
	// Notes that a worker's call left for its coordinator, in the order of the records. Absent when it left none.
	Notes []CoordinatorNote `json:"notes,omitempty"`
	// Text changes the call made, one per file, from the text before its first write to the text after its last, in the order the files were first written.
	FileEdits []FileEditSnapshot `json:"file_edits,omitempty"`
	// Further text changes the call made that file_edits does not hold because the result reached its bound. Source history holds them.
	FileEditsOmitted int               `json:"file_edits_omitted,omitempty"`
	OverlayPromotion *OverlayPromotion `json:"overlay_promotion,omitempty"`
	Visual           *VisualArtifact   `json:"visual,omitempty"`
	// The newest decision on the call.
	CheckpointDecision *CheckpointDecisionMeta `json:"checkpoint_decision,omitempty"`
	// True when checkpoint_decision came after the decision the result was recorded with, or after a result recorded without one. The model reads every further decision in its own person_decision message.
	FurtherDecision bool `json:"further_decision,omitempty"`
	// With further_decision, the decision the result was recorded with.
	RecordedDecision *CheckpointDecisionMeta `json:"recorded_decision,omitempty"`
	// Bounded exceptional external-access detail for this tool result when the host recorded mediated endpoints, local-socket authority, direct IP, or detection citations on the action.
	ExternalAccess *ExternalAccess `json:"external_access,omitempty"`
	// Resolved skill behind a skills_read activation. The host stamps every field from the same catalog entry the activation envelope was rendered from, so the skill chicklet never parses that envelope's prose.
	Skill *SkillActivation `json:"skill,omitempty"`
	// Set when the tool returned while its process was still running; absent means the call finished. Presence is what keeps a chicklet live.
	Process *ToolProcessHandle `json:"process,omitempty"`
	// The review verdict that a call of an older chat recorded. Newer calls write verdicts as rows. The card renders these stated facts, never the result prose.
	Verdict *VerdictOutcome `json:"verdict,omitempty"`
	// Host-observed loopback listener attribution for an http_request whose first hop connected to a loopback address.
	Listener *LoopbackListenerFact `json:"listener,omitempty"`
}

// TranscriptOrdBounds Oldest and newest message ordinals a transcript holds at read time
type TranscriptOrdBounds struct {
	FirstOrd int64 `json:"first_ord"`
	LastOrd  int64 `json:"last_ord"`
}

// TrustFileChange
type TrustFileChange struct {
	ID string `json:"id"`
	// Root identity retained even after the root is detached.
	RootID     string           `json:"root_id"`
	RootLabel  string           `json:"root_label"`
	Path       string           `json:"path"`
	SurfaceIds []TrustSurfaceId `json:"surface_ids"`
	Kind       string           `json:"kind"`
	// Exact retained text when Trust was previously opened; empty for an addition.
	Before string `json:"before"`
	// Exact text captured for this opening; empty for a removal.
	After string `json:"after"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v TrustFileChange) MarshalJSON() ([]byte, error) {
	type wire TrustFileChange
	value := wire(v)
	if value.SurfaceIds == nil {
		value.SurfaceIds = []TrustSurfaceId{}
	}
	return literaljson.Marshal(value)
}

// TrustSettingsResponse Device-wide off switches for what any project may supply. A quiet kill switch, not the primary UX — day-to-day choices are per project.
type TrustSettingsResponse struct {
	Surfaces []TrustSurfaceSetting `json:"surfaces"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v TrustSettingsResponse) MarshalJSON() ([]byte, error) {
	type wire TrustSettingsResponse
	value := wire(v)
	if value.Surfaces == nil {
		value.Surfaces = []TrustSurfaceSetting{}
	}
	return literaljson.Marshal(value)
}

// TrustSurfaceItem One concrete thing a surface supplies.
type TrustSurfaceItem struct {
	Name string `json:"name"`
	// Human-readable qualifier — an MCP transport, a pack source.
	Detail string `json:"detail,omitempty"`
	// Attached project root containing this file item.
	RootID string `json:"root_id"`
	// Root-relative path for file items.
	Path string `json:"path"`
	// Prose size hint for instruction files.
	Lines int `json:"lines,omitempty"`
}

// TrustSurfaceSetting One configurable surface with its device-level switch.
type TrustSurfaceSetting struct {
	ID      TrustSurfaceId    `json:"id"`
	Label   string            `json:"label"`
	Group   TrustSurfaceGroup `json:"group"`
	Enabled bool              `json:"enabled"`
}

// TurnClock Active-time clock of one visible user turn in a session tree. A visible turn opens when a person's prompt starts an idle root session and lasts until the next such prompt; host and worker continuations accrue to it. The live clock is published on the edges where it transitions: the first executing prompt in, the last executing prompt out, and a new visible user turn. Clients tick locally between edges as active_ms + (now − running_at), so no event is needed while it merely advances. Transcript pages carry the same shape for each turn they open.
type TurnClock struct {
	// Root session the clock belongs to.
	SessionID string `json:"session_id"`
	// The user message that opened the visible turn. Omitted while the session tree has run without a person's prompt opening one.
	OpeningMessageID string `json:"opening_message_id,omitempty"`
	// Banked active time for the visible user turn in milliseconds. Accrues while at least one prompt in the session tree is executing, including an approval wait inside that execution. Pauses between executions. Resets when a new root user turn begins.
	ActiveMs int64 `json:"active_ms"`
	// The part of active_ms, banked in milliseconds, during which no execution in the session tree was waiting on a person's decision, such as a tool approval or an edit review.
	WorkMs int64 `json:"work_ms"`
	// Whether the clock is currently advancing (a turn is in flight).
	Running bool `json:"running"`
	// RFC 3339 instant the clock resumed; present only while running.
	RunningAt string `json:"running_at,omitempty"`
	// RFC 3339 instant the clock last paused, which is when the visible turn's work last finished. Omitted before the first pause; a continuation that resumes the clock keeps the previous value.
	SettledAt string `json:"settled_at,omitempty"`
}

// TurnComparisonSource What one turn did to one file: the state the turn found through the
// state it left. It starts where the turn baseline's scope comparison
// starts and ends at the turn's own last state, so a later turn's work
// never lands in an earlier turn's range.
type TurnComparisonSource struct {
	Kind          string `json:"kind"`
	FileID        string `json:"file_id"`
	SessionID     string `json:"session_id"`
	Turn          int    `json:"turn"`
	MarkUserEdits *bool  `json:"mark_user_edits,omitempty"`
}

// TurnEffect What an applied record row did to the turn of the call that wrote it.
type TurnEffect struct {
	Kind TurnEffectKind `json:"kind"`
	// Declared record operation that wrote the row.
	Operation string `json:"operation"`
	// ID of the row.
	RowID string `json:"row_id,omitempty"`
	// Worker whose round the row ended or parked. Absent for the coordinator's own turn.
	WorkerID string `json:"worker_id,omitempty"`
}

// TurnLoad One decision the local decision engine recorded for a chat: what it offered a turn before the model's first call, or how it matched a request the model made. The transcript page carries the decisions of the turns it shows; the turn_load event carries each one as it lands. An abstained decision is recorded like any other, with its reason.
type TurnLoad struct {
	SessionID string          `json:"session_id"`
	Trigger   TurnLoadTrigger `json:"trigger"`
	// The transcript message that opened the turn the decision belongs to: a person's prompt, a worker assignment, or a standing watch run's prompt.
	OpeningMessageID string `json:"opening_message_id"`
	// The model call that asked: the request_tools or skills_read call, or the loadable tool call of a tool_event. Omitted for a turn decision.
	ToolCallID string `json:"tool_call_id,omitempty"`
	// Present when an engine answered.
	Engine *TurnLoadEngine `json:"engine,omitempty"`
	// True when no engine answered; reason says why.
	Abstained bool   `json:"abstained"`
	Reason    string `json:"reason,omitempty"`
	// Wall time of the decision.
	ElapsedMs int64         `json:"elapsed_ms"`
	Kind      *TurnLoadKind `json:"kind,omitempty"`
	// Tools the surface offers on every call of the turn, sorted by name; empty outside a turn decision.
	Floor []string `json:"floor"`
	// The standing tools beyond the floor once a turn decision applied, sorted by name; empty outside a turn decision.
	Tools []TurnLoadTool `json:"tools"`
	// Present on a turn decision.
	Boundary *TurnLoadBoundary `json:"boundary,omitempty"`
	// The skill whose body the turn carries: read at the turn decision, or by the tool_event that this receipt records.
	PreloadedSkill *TurnLoadSkill `json:"preloaded_skill,omitempty"`
	Match          *TurnLoadMatch `json:"match,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v TurnLoad) MarshalJSON() ([]byte, error) {
	type wire TurnLoad
	value := wire(v)
	if value.Floor == nil {
		value.Floor = []string{}
	}
	if value.Tools == nil {
		value.Tools = []TurnLoadTool{}
	}
	return literaljson.Marshal(value)
}

// TurnLoadBoundary Expected reuse of the standing prefix when the turn opened; history compaction does not expire this tier.
type TurnLoadBoundary struct {
	Cache  TurnLoadCacheState `json:"cache"`
	Reason TurnLoadColdReason `json:"reason,omitempty"`
	// Time since the chat's last model call started, when there was one.
	IdleMs int64 `json:"idle_ms,omitempty"`
	// How long the route keeps an idle prefix; omitted when the provider documents no figure.
	ColdAfterMs int64 `json:"cold_after_ms,omitempty"`
}

// TurnLoadEngine The local decision model that answered.
type TurnLoadEngine struct {
	// Engine name.
	Name string `json:"name"`
	// Backbone model identifier.
	Model string `json:"model,omitempty"`
	// Decision head the answer came from.
	Head string `json:"head,omitempty"`
	// The receipt's one-line engine label, name/model#head.
	Label string `json:"label"`
}

// TurnLoadKind The turn kind the engine chose, with its calibrated confidence.
type TurnLoadKind struct {
	Value      string  `json:"value"`
	Confidence float64 `json:"confidence"`
}

// TurnLoadMatch How a request_tools or skills_read text resolved to names.
type TurnLoadMatch struct {
	// The text the model wrote.
	Need string          `json:"need"`
	By   TurnLoadMatchBy `json:"by"`
	// The tools or skills the text resolved to, best first.
	Names []string `json:"names"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v TurnLoadMatch) MarshalJSON() ([]byte, error) {
	type wire TurnLoadMatch
	value := wire(v)
	if value.Names == nil {
		value.Names = []string{}
	}
	return literaljson.Marshal(value)
}

// TurnLoadSkill The skill automatically read for this turn.
type TurnLoadSkill struct {
	Name  string  `json:"name"`
	Score float64 `json:"score"`
}

// TurnLoadTool One tool the chat's standing set offered beyond the surface floor when the turn opened.
type TurnLoadTool struct {
	Tool   string             `json:"tool"`
	Source TurnLoadToolSource `json:"source"`
	// The engine's P(true) that the request needed the tool, for a predicted tool.
	P float64 `json:"p,omitempty"`
	// The request_tools text that loaded the tool, for a requested tool.
	Need string `json:"need,omitempty"`
	// The predicted tool this one loaded with, for a companion.
	With string `json:"with,omitempty"`
	// True when the tool joined on an earlier turn and stayed because the provider still held the prompt prefix.
	Carried bool `json:"carried"`
}

// UpdateApprovalsSettingsRequest Settings patch for approvals. Omit rules to preserve the global overlay. When rules is present, only deny/ask entries are accepted (any effect:allow → 400); overlay allow grants are kept. Durable allows mutate only via checkpoint resolve + POST …/grants/revoke.
type UpdateApprovalsSettingsRequest struct {
	// Optional. Omit to preserve overlay rules. Present = replace overlay deny/ask only (allows rejected).
	Rules []ApprovalRule `json:"rules,omitempty"`
	// When present, sets posture for the request scope (global or project). Omitted preserves the current overlay value (project inherits global when unset). Null resets to inherit from global (project scope only).
	ApprovalPosture *string `json:"approval_posture,omitempty"`
	// When present, toggles AI rationale on approval cards for the request scope. Omitted preserves the current value (project inherits global when unset). Null resets to inherit from global (project scope only).
	AIRationaleEnabled *bool `json:"ai_rationale_enabled,omitempty"`
	// Global scope: true disables the approval layer outright and false turns it back on. Project scope: false may restore asking for that project; true is rejected because repo content must never be able to disable approvals. Omitted preserves the current overlay value. Default false. Null resets to inherit from global (project scope only).
	NeverAsk *bool `json:"never_ask,omitempty"`
}

// UpdateBlueprintRequest Partial update — supply content and/or title (at least one). Title writes frontmatter. A provisional mint retargets onto the declared title once; `path` on the response is identity after that write.
type UpdateBlueprintRequest struct {
	Content *string `json:"content,omitempty"`
	// Display title written to frontmatter; may retarget a provisional path once
	Title *string `json:"title,omitempty"`
}

// UpdateDetectionPackRequest
type UpdateDetectionPackRequest struct {
	Enabled *bool `json:"enabled,omitempty"`
}

// UpdateEditorDocumentPresenceRequest
type UpdateEditorDocumentPresenceRequest struct {
	ClientID    string                `json:"client_id"`
	Incarnation string                `json:"incarnation"`
	Ranges      []EditorPresenceRange `json:"ranges"`
	Main        int                   `json:"main"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v UpdateEditorDocumentPresenceRequest) MarshalJSON() ([]byte, error) {
	type wire UpdateEditorDocumentPresenceRequest
	value := wire(v)
	if value.Ranges == nil {
		value.Ranges = []EditorPresenceRange{}
	}
	return literaljson.Marshal(value)
}

// UpdateExtensionMetaPackRequest expected_revision and at least one change.
type UpdateExtensionMetaPackRequest struct {
	Enabled          *bool  `json:"enabled,omitempty"`
	ExpectedRevision string `json:"expected_revision"`
}

// UpdateExtensionPackRequest expected_revision and at least one change.
type UpdateExtensionPackRequest struct {
	Enabled          *bool  `json:"enabled,omitempty"`
	ExpectedRevision string `json:"expected_revision"`
}

// UpdateExtensionUnitRequest expected_revision and at least one change.
type UpdateExtensionUnitRequest struct {
	Enabled *bool `json:"enabled,omitempty"`
	// Selected winner pack id, or null to clear the explicit own selection
	OwnPackID        *string `json:"own_pack_id,omitempty"`
	ExpectedRevision string  `json:"expected_revision"`
}

// UpdateFileSummariesSettingsRequest
type UpdateFileSummariesSettingsRequest struct {
	Enabled bool `json:"enabled,omitempty"`
}

// UpdateHostResourceRequest
type UpdateHostResourceRequest struct {
	Access HostResourceAccessSetting `json:"access,omitempty"`
}

// UpdateManagedSecretRequest Administers one capability. Omitted fields are left as they stand, and nothing here reaches the stored value. A revoked capability is terminal and accepts no update.
type UpdateManagedSecretRequest struct {
	Name    *string `json:"name,omitempty"`
	Purpose *string `json:"purpose,omitempty"`
	// Deadline after which the agent may no longer substitute this capability; null removes the deadline.
	AgentUseEndsAt *time.Time `json:"agent_use_ends_at,omitempty"`
	// Scope only widens. Promoting a chat capability to `project` lets it outlive the chat that created it, and requires a purpose. Narrowing a project capability has no honest target chat, so it is refused.
	Scope *string `json:"scope,omitempty"`
}

// UpdateMcpProviderRequest Patch enablement and/or mutable connection fields.
type UpdateMcpProviderRequest struct {
	Enabled     *bool           `json:"enabled,omitempty"`
	ToolLoading *McpToolLoading `json:"tool_loading,omitempty"`
	Command     *string         `json:"command,omitempty"`
	Args        *[]string       `json:"args,omitempty"`
	// HTTP MCP URL. A host:port without a scheme is accepted: loopback becomes http://, any other host becomes https://. Remote http:// is refused.
	URL *string `json:"url,omitempty"`
	// Stdio env map (write-only; omit to leave unchanged).
	Env *map[string]string `json:"env,omitempty"`
	// Static HTTP headers (write-only; omit to leave unchanged).
	Headers *map[string]string `json:"headers,omitempty"`
	// Write-only static token. Placement follows credential_wire (default Authorization: Bearer).
	Token          *string            `json:"token,omitempty"`
	CredentialWire *McpCredentialWire `json:"credential_wire,omitempty"`
	// Header name when credential_wire is header.
	CredentialHeader *string `json:"credential_header,omitempty"`
}

// UpdatePowerSettingsRequest
type UpdatePowerSettingsRequest struct {
	KeepAwakeWhileWorking bool `json:"keep_awake_while_working,omitempty"`
}

// UpdateProjectRequest
type UpdateProjectRequest struct {
	Name    *string `json:"name,omitempty"`
	Starred *bool   `json:"starred,omitempty"`
}

// UpdateProjectRootRequest
type UpdateProjectRootRequest struct {
	IsPrimary *bool `json:"is_primary,omitempty"`
	// Rename the display label / @label addressing token; empty rejected, unique per project (case-insensitive).
	Label *string `json:"label,omitempty"`
}

// UpdateProjectScannerRequest
type UpdateProjectScannerRequest struct {
	Enabled *bool `json:"enabled,omitempty"`
}

// UpdateProjectTrustRequest
type UpdateProjectTrustRequest struct {
	// Partial surface id to enabled; unnamed surfaces keep their value.
	Enabled map[string]bool `json:"enabled,omitempty"`
}

// UpdateProviderRequest
type UpdateProviderRequest struct {
	// Null restores the provider kind endpoint. Empty for kinds whose endpoint is derived.
	BaseURL *string `json:"base_url,omitempty"`
	// Human-facing display name. Null restores the instance id.
	Label *string `json:"label,omitempty"`
	// Optional catalog hint naming a conventional environment variable (docs / UI only). Does not configure or authenticate the AI provider — keys must be saved via the credential routes. Null restores the kind hint.
	APIKeyEnv *string `json:"api_key_env,omitempty"`
	// Whether this AI provider needs an API key. Null inherits the provider kind default.
	RequiresAPIKey *bool `json:"requires_api_key,omitempty"`
	// Generation concurrency override. An omitted override uses the provider default.
	MaxConcurrentRequests *int `json:"max_concurrent_requests,omitempty"`
	// True trusts the destination this update resolves with detected credentials; false withdraws it. Omit to keep the stored decision, which the host withdraws on its own when the update changes the destination. Null withdraws the stored trust decision.
	SecretScreenTrusted *bool `json:"secret_screen_trusted,omitempty"`
	// Configured model overrides. Null clears stored overrides so live discovery supplies available models.
	Models []ProviderModelConfig `json:"models,omitempty"`
}

// UpdateReviewSettingsRequest
type UpdateReviewSettingsRequest struct {
	ReviewPaths []ContentReviewRule `json:"review_paths,omitempty"`
	// Optional revision from the prior snapshot; when supplied, PATCH fails with 409 if the layer changed concurrently.
	ExpectedRevision string `json:"expected_revision,omitempty"`
}

// UpdateScannerRequest
type UpdateScannerRequest struct {
	Engine              string             `json:"engine,omitempty"`
	ScopeKind           string             `json:"scope_kind,omitempty"`
	Command             []string           `json:"command,omitempty"`
	OutputParser        string             `json:"output_parser,omitempty"`
	MapperID            string             `json:"mapper_id,omitempty"`
	Categories          []string           `json:"categories,omitempty"`
	Label               string             `json:"label,omitempty"`
	Description         string             `json:"description,omitempty"`
	SkipIfBinaryMissing *bool              `json:"skip_if_binary_missing,omitempty"`
	Runtime             *ScanRuntimePolicy `json:"runtime,omitempty"`
	Env                 []string           `json:"env,omitempty"`
	// When replacing a host row with a full user external, must be external
	Driver string `json:"driver,omitempty"`
}

// UpdateSecurityScannersSettingsRequest
type UpdateSecurityScannersSettingsRequest struct {
	Enabled           bool              `json:"enabled,omitempty"`
	LandedChangeScope LandedChangeScope `json:"landed_change_scope,omitempty"`
	SourceVerify      SourceVerify      `json:"source_verify,omitempty"`
}

// UpdateSessionRequest One session lifecycle command. Exactly one of title, archived, pinned, pin_position, or mode is required; compound commands are rejected without changing the session.
type UpdateSessionRequest struct {
	// Changes the root chat mode. A started chat can only move from Ask to Agent.
	Mode *SessionMode `json:"mode,omitempty"`
	// User-set display title; empty after trim is rejected
	Title *string `json:"title,omitempty"`
	// true moves the session out of the working set (sidebar, attention, default list); false restores it. History and search are untouched.
	Archived *bool `json:"archived,omitempty"`
	// true adds the session to the end of its project's pinned chats; false unpins it. Archived and worker child sessions cannot be pinned.
	Pinned *bool `json:"pinned,omitempty"`
	// Moves a pinned session to this 1-based position in its project's pinned order; a position past the end moves it last. The project's pinned chats are renumbered 1…n.
	PinPosition *int `json:"pin_position,omitempty"`
}

// UpdateSourceChatLocationRequest
type UpdateSourceChatLocationRequest struct {
	// Whether the chat's Files section hides the location; omitted keeps it.
	Hidden *bool `json:"hidden,omitempty"`
}

// UpdateStandingWatchRequest
type UpdateStandingWatchRequest struct {
	Revision      int                  `json:"revision"`
	Name          *string              `json:"name,omitempty"`
	Prompt        *string              `json:"prompt,omitempty"`
	Conditions    []WatchCondition     `json:"conditions,omitempty"`
	Gate          *WatchGate           `json:"gate,omitempty"`
	ClearGate     bool                 `json:"clear_gate,omitempty"`
	MinGapMinutes *int                 `json:"min_gap_minutes,omitempty"`
	Target        *StandingWatchTarget `json:"target,omitempty"`
	// A registered workflow id, optionally pinned as id@version, or the DefaultWorkflowId value for the chat's default workflow.
	WorkflowID           *string                   `json:"workflow_id,omitempty"`
	ModelID              *string                   `json:"model_id,omitempty"`
	RunSpendLimitNanoUsd *int64                    `json:"run_spend_limit_nano_usd,omitempty"`
	AllowUnpriced        *bool                     `json:"allow_unpriced,omitempty"`
	DailyRunCap          *int                      `json:"daily_run_cap,omitempty"`
	TimeZone             *string                   `json:"time_zone,omitempty"`
	State                *StandingWatchUpdateState `json:"state,omitempty"`
}

// UpdateTrustSettingsRequest
type UpdateTrustSettingsRequest struct {
	// Partial surface id to enabled; unnamed surfaces keep their value.
	Enabled map[string]bool `json:"enabled,omitempty"`
}

// UpdateVerifySettingsRequest
type UpdateVerifySettingsRequest struct {
	Test string `json:"test,omitempty"`
}

// UpdateWatchDeliveryRequest
type UpdateWatchDeliveryRequest struct {
	Delivery string `json:"delivery"`
}

// UpdateWebResearchProviderRequest
type UpdateWebResearchProviderRequest struct {
	Config map[string]string `json:"config,omitempty"`
}

// UpdateWebResearchSettingsRequest
type UpdateWebResearchSettingsRequest struct {
	Warming       *bool `json:"warming,omitempty"`
	GuessDomains  *bool `json:"guess_domains,omitempty"`
	SearchEnabled *bool `json:"search_enabled,omitempty"`
	// Complete replacement provider set when supplied. An empty array disables every search provider.
	EnabledProviders []string `json:"enabled_providers,omitempty"`
}

// VerdictOutcome A recorded review_loop verdict with its validated citation provenance. Terminal verdicts always carry grounding.
type VerdictOutcome struct {
	// The submitted verdict enum value.
	Verdict string `json:"verdict"`
	// True when the gate was satisfied and the host is advancing.
	Terminal bool `json:"terminal,omitempty"`
	// Review round counter after this submission.
	Attempt      int    `json:"attempt,omitempty"`
	IterationCap int    `json:"iteration_cap,omitempty"`
	EvidenceKey  string `json:"evidence_key,omitempty"`
	Phase        string `json:"phase,omitempty"`
	// Host citation audit of the verdict's cited evidence.
	Grounding *CitationGrounding `json:"grounding,omitempty"`
}

// VerifySettingsResponse
type VerifySettingsResponse struct {
	Scope             SettingsScope         `json:"scope"`
	Test              string                `json:"test"`
	VerifyPath        string                `json:"verify_path"`
	DetectedCommand   string                `json:"detected_command,omitempty"`
	DetectedSource    string                `json:"detected_source,omitempty"`
	BackendConfigured bool                  `json:"backend_configured"`
	SuggestionState   VerifySuggestionState `json:"suggestion_state,omitempty"`
	Dismissed         bool                  `json:"dismissed,omitempty"`
	// Present on project scope when the project's verify.yaml could not be applied. No test command is declared while it stands, and the project's verify settings cannot be saved until the file is fixed.
	Rejected []ProjectSettingsRejectedRow `json:"rejected,omitempty"`
}

// VersionComparisonSource
type VersionComparisonSource struct {
	Kind      string `json:"kind"`
	VersionID string `json:"version_id"`
}

// ViewContext What the sender had in view when this prompt opened a turn, across their visible windows, most recently focused first. The agent is told it only when it differs from the view before it in the agent's history. Empty lists and no folder or search mean nothing was in view; that is recorded only to end an earlier view.
type ViewContext struct {
	// Files shown in a visible editor, with that editor's selection.
	Editors []ViewEditor `json:"editors"`
	// Read-only files from private worker workspaces shown in a visible viewer, most recently focused first.
	WorkerFiles []ViewWorkerFile `json:"worker_files,omitempty"`
	// Files shown in a visible diff.
	Diffs  []ViewPath  `json:"diffs"`
	Folder *ViewPath   `json:"folder,omitempty"`
	Search *ViewSearch `json:"search,omitempty"`
	// Security findings open or selected in a visible security view.
	Findings []ViewFinding `json:"findings"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v ViewContext) MarshalJSON() ([]byte, error) {
	type wire ViewContext
	value := wire(v)
	if value.Editors == nil {
		value.Editors = []ViewEditor{}
	}
	if value.Diffs == nil {
		value.Diffs = []ViewPath{}
	}
	if value.Findings == nil {
		value.Findings = []ViewFinding{}
	}
	return literaljson.Marshal(value)
}

// ViewEditor
type ViewEditor struct {
	RootID string `json:"root_id"`
	// Opens a file beyond every attached folder, which its path alone cannot.
	FileID      string         `json:"file_id,omitempty"`
	Path        string         `json:"path"`
	DisplayPath string         `json:"display_path"`
	Unsaved     bool           `json:"unsaved"`
	Selection   *ViewSelection `json:"selection,omitempty"`
}

// ViewFinding
type ViewFinding struct {
	Fingerprint string        `json:"fingerprint"`
	RuleID      string        `json:"rule_id"`
	Level       FindingLevel  `json:"level"`
	Location    *ViewLocation `json:"location,omitempty"`
}

// ViewLocation
type ViewLocation struct {
	RootID      string `json:"root_id"`
	Path        string `json:"path"`
	DisplayPath string `json:"display_path"`
	Line        int    `json:"line,omitempty"`
}

// ViewPath
type ViewPath struct {
	RootID string `json:"root_id"`
	// Root-relative slash path.
	Path string `json:"path"`
	// The path as the agent was shown it, @label-qualified off the primary root.
	DisplayPath string `json:"display_path"`
	// Worker workspace key when the path belongs to a worker workspace.
	WorkspaceKey string `json:"workspace_key,omitempty"`
	// Worker session name when the path belongs to a worker workspace.
	WorkerName string `json:"worker_name,omitempty"`
}

// ViewReportEditor The document a visible editor shows; its selection is the window's editor presence.
type ViewReportEditor struct {
	DocumentID string `json:"document_id"`
}

// ViewReportFinding
type ViewReportFinding struct {
	Fingerprint string              `json:"fingerprint"`
	RuleID      string              `json:"rule_id"`
	Level       FindingLevel        `json:"level"`
	Location    *ViewReportLocation `json:"location,omitempty"`
}

// ViewReportLocation
type ViewReportLocation struct {
	RootID string `json:"root_id"`
	Path   string `json:"path"`
	Line   int    `json:"line,omitempty"`
}

// ViewReportPath
type ViewReportPath struct {
	RootID string `json:"root_id"`
	Path   string `json:"path"`
	// Worker workspace key when the path belongs to a worker workspace.
	WorkspaceKey string `json:"workspace_key,omitempty"`
	// Opaque incarnation token of the worker workspace when the report was produced.
	Incarnation string `json:"incarnation,omitempty"`
}

// ViewReportPreview A read-only worker workspace document shown in a visible viewer, which has no editor document identity.
type ViewReportPreview struct {
	// Worker workspace key addressing the worker workspace.
	WorkspaceKey string `json:"workspace_key"`
	// Opaque incarnation token of the worker workspace when the report was produced.
	Incarnation string         `json:"incarnation"`
	RootID      string         `json:"root_id"`
	Path        string         `json:"path"`
	Selection   *ViewSelection `json:"selection,omitempty"`
}

// ViewReportSearch
type ViewReportSearch struct {
	Query string              `json:"query"`
	Hit   *ViewReportLocation `json:"hit,omitempty"`
}

// ViewSearch
type ViewSearch struct {
	Query string        `json:"query"`
	Hit   *ViewLocation `json:"hit,omitempty"`
}

// ViewSelection The editor's main selection.
type ViewSelection struct {
	StartLine int `json:"start_line"`
	EndLine   int `json:"end_line"`
	// No text is selected; start_line is the cursor's line.
	Cursor bool `json:"cursor"`
}

// ViewWorkerFile A read-only file from a worker workspace shown in a visible viewer.
type ViewWorkerFile struct {
	// Worker workspace key addressing the worker workspace.
	WorkspaceKey string `json:"workspace_key"`
	// Worker session name (the board name, as its instructions name it).
	WorkerName string `json:"worker_name"`
	RootID     string `json:"root_id"`
	// Root-relative slash path.
	Path string `json:"path"`
	// The path as the agent was shown it, @label-qualified off the primary captured root.
	DisplayPath string         `json:"display_path"`
	Selection   *ViewSelection `json:"selection,omitempty"`
}

// VisualArtifact
type VisualArtifact struct {
	ID             string               `json:"id"`
	Mime           string               `json:"mime"`
	Bytes          []byte               `json:"bytes,omitempty"`
	StoreRef       bool                 `json:"store_ref,omitempty"`
	Source         VisualArtifactSource `json:"source"`
	Caption        string               `json:"caption,omitempty"`
	EvidenceHandle string               `json:"evidence_handle,omitempty"`
	// Held browser page that produced live-tool media.
	PageID string `json:"page_id,omitempty"`
	// Wall-clock start of a time-based visual recording.
	RecordedAt *time.Time `json:"recorded_at,omitempty"`
	// Duration of a time-based visual recording in milliseconds.
	DurationMS int64 `json:"duration_ms,omitempty"`
	// Raster width in pixels, read from the stored image header. Absent for non-raster media.
	Width int `json:"width,omitempty"`
	// Raster height in pixels, read from the stored image header. Absent for non-raster media.
	Height int `json:"height,omitempty"`
	// When true, host attaches this image on vision-capable models
	Perceive bool `json:"perceive,omitempty"`
	// Originating tool_use id for perceive attach
	ToolCallID string `json:"tool_call_id,omitempty"`
	// Assistant transcript row that originated this artifact.
	OriginMessageID string `json:"origin_message_id,omitempty"`
}

// WatchCalendarSchedule
type WatchCalendarSchedule struct {
	Days  []string `json:"days"`
	Times []string `json:"times"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WatchCalendarSchedule) MarshalJSON() ([]byte, error) {
	type wire WatchCalendarSchedule
	value := wire(v)
	if value.Days == nil {
		value.Days = []string{}
	}
	if value.Times == nil {
		value.Times = []string{}
	}
	return literaljson.Marshal(value)
}

// WatchCondition
type WatchCondition struct {
	Kind      WatchConditionKind `json:"kind"`
	ProcessID string             `json:"process_id,omitempty"`
	Cursor    int64              `json:"cursor,omitempty"`
	URL       string             `json:"url,omitempty"`
	Host      string             `json:"host,omitempty"`
	Port      int                `json:"port,omitempty"`
	TimeZone  string             `json:"time_zone,omitempty"`
	DelayMs   *int64             `json:"delay_ms,omitempty"`
	// A local wall minute in the watch time zone or an RFC 3339 instant with an explicit offset.
	At           string                 `json:"at,omitempty"`
	EveryMinutes *int64                 `json:"every_minutes,omitempty"`
	Calendar     *WatchCalendarSchedule `json:"calendar,omitempty"`
	RootID       string                 `json:"root_id,omitempty"`
	Path         string                 `json:"path,omitempty"`
	Glob         string                 `json:"glob,omitempty"`
	IncludeOwn   bool                   `json:"include_own,omitempty"`
	Ref          string                 `json:"ref,omitempty"`
}

// WatchEvent
type WatchEvent struct {
	// Monotone project watch event position, independent of the editable watch revision.
	Sequence  int64         `json:"sequence"`
	Action    string        `json:"action"`
	WatchID   string        `json:"watch_id"`
	OwnerKind string        `json:"owner_kind"`
	ProjectID string        `json:"project_id"`
	SessionID string        `json:"session_id,omitempty"`
	Handle    string        `json:"handle,omitempty"`
	Revision  int           `json:"revision"`
	Watch     *ProjectWatch `json:"watch,omitempty"`
}

// WatchGate
type WatchGate struct {
	Kind   WatchGateKind `json:"kind"`
	RootID string        `json:"root_id,omitempty"`
	Path   string        `json:"path,omitempty"`
	Glob   string        `json:"glob,omitempty"`
	Ref    string        `json:"ref,omitempty"`
}

// WatchRun
type WatchRun struct {
	// Monotone project watch event position, independent of the editable watch revision.
	Sequence          int64              `json:"sequence"`
	WatchState        WatchRunWatchState `json:"watch_state"`
	ReservedAt        *time.Time         `json:"reserved_at,omitempty"`
	RunID             string             `json:"run_id"`
	WatchID           string             `json:"watch_id"`
	WatchName         string             `json:"watch_name"`
	ProjectID         string             `json:"project_id"`
	Status            string             `json:"status"`
	ScheduledAt       time.Time          `json:"scheduled_at"`
	SessionID         string             `json:"session_id,omitempty"`
	MissedCount       int                `json:"missed_count"`
	ConditionDetail   map[string]any     `json:"condition_detail,omitempty"`
	SpendLimitNanoUsd int64              `json:"spend_limit_nano_usd"`
	AllowUnpriced     bool               `json:"allow_unpriced"`
	CreatedAt         time.Time          `json:"created_at"`
	StartedAt         *time.Time         `json:"started_at,omitempty"`
	EndedAt           *time.Time         `json:"ended_at,omitempty"`
}

// WatchRunEvent
type WatchRunEvent struct {
	RunID     string   `json:"run_id"`
	WatchID   string   `json:"watch_id"`
	ProjectID string   `json:"project_id"`
	Revision  int      `json:"revision"`
	Run       WatchRun `json:"run"`
}

// WatchRunListResponse
type WatchRunListResponse struct {
	Runs       []WatchRun `json:"runs"`
	NextCursor string     `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WatchRunListResponse) MarshalJSON() ([]byte, error) {
	type wire WatchRunListResponse
	value := wire(v)
	if value.Runs == nil {
		value.Runs = []WatchRun{}
	}
	return literaljson.Marshal(value)
}

// WebResearchCredentialRejection The provider rejected the credential currently in this slot. Clears when the credential changes or the provider is tested.
type WebResearchCredentialRejection struct {
	// Machine error code from the provider response, or http_<status>.
	Code       string    `json:"code"`
	ObservedAt time.Time `json:"observed_at"`
}

// WebResearchDirectCardContent
type WebResearchDirectCardContent struct {
	ProviderID string `json:"provider_id"`
	Kind       string `json:"kind"`
	Label      string `json:"label"`
}

// WebResearchDirectStatus
type WebResearchDirectStatus struct {
	Configured bool                         `json:"configured"`
	Card       WebResearchDirectCardContent `json:"card"`
}

// WebResearchIndexHealth
type WebResearchIndexHealth struct {
	WritesApplied  int64 `json:"writes_applied"`
	WritesDropped  int64 `json:"writes_dropped"`
	WritesFailed   int64 `json:"writes_failed"`
	QueueHighWater int64 `json:"queue_high_water"`
	LastEvictMs    int64 `json:"last_evict_ms"`
	LastEvictRows  int64 `json:"last_evict_rows"`
	LastEvictBytes int64 `json:"last_evict_bytes"`
	LastSearchMs   int64 `json:"last_search_ms"`
	MaxSearchMs    int64 `json:"max_search_ms"`
}

// WebResearchIndexStatus
type WebResearchIndexStatus struct {
	Available bool                      `json:"available"`
	Docs      int64                     `json:"docs"`
	Hosts     int64                     `json:"hosts"`
	Bytes     int64                     `json:"bytes"`
	Verified  int64                     `json:"verified"`
	Warmed    int64                     `json:"warmed"`
	WarmHits  int64                     `json:"warm_hits"`
	Warming   bool                      `json:"warming"`
	Health    WebResearchIndexHealth    `json:"health"`
	Activity  []WebResearchWarmActivity `json:"activity"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WebResearchIndexStatus) MarshalJSON() ([]byte, error) {
	type wire WebResearchIndexStatus
	value := wire(v)
	if value.Activity == nil {
		value.Activity = []WebResearchWarmActivity{}
	}
	return literaljson.Marshal(value)
}

// WebResearchProviderMeta
type WebResearchProviderMeta struct {
	ID                 WebSearchProvider               `json:"id"`
	Kind               WebResearchProviderKind         `json:"kind"`
	Label              string                          `json:"label"`
	Roles              []WebResearchProviderRole       `json:"roles"`
	DefaultEnabled     bool                            `json:"default_enabled,omitempty"`
	Configured         bool                            `json:"configured"`
	CredentialPresent  bool                            `json:"credential_present"`
	CredentialSource   WebResearchCredentialSource     `json:"credential_source,omitempty"`
	CredentialSlot     string                          `json:"credential_slot,omitempty"`
	CredentialRejected *WebResearchCredentialRejection `json:"credential_rejected,omitempty"`
	// Catalog flag — when true, endpoint may use http and private/LAN addresses (still blocking loopback and link-local metadata).
	AllowPrivateEndpoint bool              `json:"allow_private_endpoint,omitempty"`
	Config               map[string]string `json:"config,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WebResearchProviderMeta) MarshalJSON() ([]byte, error) {
	type wire WebResearchProviderMeta
	value := wire(v)
	if value.Roles == nil {
		value.Roles = []WebResearchProviderRole{}
	}
	return literaljson.Marshal(value)
}

// WebResearchProvidersResponse
type WebResearchProvidersResponse struct {
	Direct    WebResearchDirectStatus   `json:"direct"`
	Providers []WebResearchProviderMeta `json:"providers"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WebResearchProvidersResponse) MarshalJSON() ([]byte, error) {
	type wire WebResearchProvidersResponse
	value := wire(v)
	if value.Providers == nil {
		value.Providers = []WebResearchProviderMeta{}
	}
	return literaljson.Marshal(value)
}

// WebResearchSettings
type WebResearchSettings struct {
	// Background index warming from explicitly shared URLs and explicit web activity.
	Warming bool `json:"warming"`
	// When results are thin, a model may scout hosts to fill the index.
	GuessDomains  bool `json:"guess_domains"`
	SearchEnabled bool `json:"search_enabled"`
	// Complete enabled provider set. An empty array enables no search provider.
	EnabledProviders []string `json:"enabled_providers"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WebResearchSettings) MarshalJSON() ([]byte, error) {
	type wire WebResearchSettings
	value := wire(v)
	if value.EnabledProviders == nil {
		value.EnabledProviders = []string{}
	}
	return literaljson.Marshal(value)
}

// WebResearchWarmActivity
type WebResearchWarmActivity struct {
	At         string              `json:"at"`
	Trigger    IndexWarmingTrigger `json:"trigger"`
	Tier       IndexWarmingTier    `json:"tier,omitempty"`
	Topic      string              `json:"topic,omitempty"`
	Hosts      []string            `json:"hosts,omitempty"`
	Pages      int                 `json:"pages,omitempty"`
	DurationMs int64               `json:"duration_ms,omitempty"`
	SkipReason string              `json:"skip_reason,omitempty"`
	SessionID  string              `json:"session_id,omitempty"`
}

// WorkerChangeReport
type WorkerChangeReport struct {
	ChangedPaths   []string            `json:"changed_paths,omitempty"`
	Changed        *ChangedPathSummary `json:"changed,omitempty"`
	WorkspaceDirty bool                `json:"workspace_dirty,omitempty"`
	// Source content identity at settlement, present only with source_root_digest.
	SourceRevision string `json:"source_revision,omitempty"`
	// Root identity for the settled source revision.
	SourceRootDigest string `json:"source_root_digest,omitempty"`
	// Host receipt IDs available for comparison when the worker settled.
	SettledCheckIds []string `json:"settled_check_ids,omitempty"`
	// A worker that was stopped or failed changed files that no checkpoint could hold, so they are in the recovery folder and not in its result.
	ChangesInRecoveryFolder bool `json:"changes_in_recovery_folder,omitempty"`
	// The workspace that alone holds the changes of a worker that was stopped or failed. Absent once a later result or the recovery folder holds them, and when the workspace is gone.
	ChangesInWorkspace string           `json:"changes_in_workspace,omitempty"`
	SurveyTools        []string         `json:"survey_tools,omitempty"`
	ReceiptCount       int              `json:"receipt_count,omitempty"`
	DiffStat           []WorkerDiffStat `json:"diff_stat,omitempty"`
}

// WorkerCompletionFinding
type WorkerCompletionFinding struct {
	Path     string `json:"path"`
	Evidence string `json:"evidence,omitempty"`
	Line     int    `json:"line,omitempty"`
	Excerpt  string `json:"excerpt,omitempty"`
	// Host-resolved citation the parent can use.
	Cite         string `json:"cite,omitempty"`
	Note         string `json:"note,omitempty"`
	Claim        string `json:"claim,omitempty"`
	Adversary    string `json:"adversary,omitempty"`
	Precondition string `json:"precondition,omitempty"`
	Severity     string `json:"severity,omitempty"`
}

// WorkerCompletionReport
type WorkerCompletionReport struct {
	FindingDispositions []WorkerFindingDisposition `json:"finding_dispositions,omitempty"`
	CoverageGaps        []WorkerCoverageGap        `json:"coverage_gaps,omitempty"`
	CoverageReview      *CoverageReview            `json:"coverage_review,omitempty"`
	Verification        *CitationVerification      `json:"verification,omitempty"`
	// Leg status the worker declared; leg_status is the host-graded status.
	DeclaredLegStatus CompletionLegStatus `json:"declared_leg_status,omitempty"`
	// Host-graded leg status.
	LegStatus         CompletionLegStatus       `json:"leg_status"`
	FilesModified     []string                  `json:"files_modified,omitempty"`
	ObjectivesMet     []string                  `json:"objectives_met,omitempty"`
	RemainingRisk     []string                  `json:"remaining_risk,omitempty"`
	SuggestedNextTask string                    `json:"suggested_next_task,omitempty"`
	Brief             string                    `json:"brief,omitempty"`
	Findings          []WorkerCompletionFinding `json:"findings,omitempty"`
	CitedURLs         []string                  `json:"cited_urls,omitempty"`
	// Handles of the worker's own earlier results this report builds on, cited as historical evidence.
	CitedResults        []string                   `json:"cited_results,omitempty"`
	EvidenceObligations []WorkerEvidenceObligation `json:"evidence_obligations,omitempty"`
}

// WorkerContextUsage Per-worker context occupancy mirrored to the Den worker-card ring: prompt tokens on the latest turn against the model window, plus the compaction trigger point. Same shape the coordinator context ring uses.
type WorkerContextUsage struct {
	// Prompt tokens on the worker's latest turn — current window occupancy
	PromptTokens int `json:"prompt_tokens,omitempty"`
	// Model context window in tokens; the ring's denominator
	Window int `json:"window,omitempty"`
	// Prompt-token level at which compaction fires for this worker
	CompactionThreshold int `json:"compaction_threshold,omitempty"`
}

// WorkerCoverageGap
type WorkerCoverageGap struct {
	// Worker-local gap id; the host scopes it to the task.
	ID      string   `json:"id"`
	Subject string   `json:"subject"`
	Reason  string   `json:"reason"`
	Paths   []string `json:"paths,omitempty"`
}

// WorkerDecisionRequest
type WorkerDecisionRequest struct {
	// Host-assigned durable identifier for this worker decision request
	DecisionID     string             `json:"decision_id,omitempty"`
	WorkerID       string             `json:"worker_id"`
	ChildSessionID string             `json:"child_session_id"`
	Question       string             `json:"question"`
	Options        []string           `json:"options"`
	BlockerClass   WorkerBlockerClass `json:"blocker_class"`
	// Optional session-tree VisualArtifact the worker wants judged
	ArtifactID string `json:"artifact_id,omitempty"`
	// Optional 2–4 session-tree visuals for a compare preference
	ArtifactIDs []string `json:"artifact_ids,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WorkerDecisionRequest) MarshalJSON() ([]byte, error) {
	type wire WorkerDecisionRequest
	value := wire(v)
	if value.Options == nil {
		value.Options = []string{}
	}
	return literaljson.Marshal(value)
}

// WorkerDependency
type WorkerDependency struct {
	WorkerID string                `json:"worker_id"`
	State    WorkerDependencyState `json:"state"`
}

// WorkerDiffStat
type WorkerDiffStat struct {
	Path       string `json:"path"`
	Insertions int    `json:"insertions"`
	Deletions  int    `json:"deletions"`
}

// WorkerDispatch
type WorkerDispatch struct {
	WorkerID string `json:"worker_id"`
	// Roster display label at dispatch. Older stored dispatches may omit it.
	Label string `json:"label,omitempty"`
	// True when the round was to begin only after the workers it follows. Absent when it could begin at once.
	Waiting        bool   `json:"waiting,omitempty"`
	ChildSessionID string `json:"child_session_id,omitempty"`
	AgentType      string `json:"agent_type,omitempty"`
	DelegationID   string `json:"delegation_id,omitempty"`
	LegID          string `json:"leg_id,omitempty"`
}

// WorkerEvent
type WorkerEvent struct {
	Dependencies []WorkerDependency `json:"dependencies,omitempty"`
	WorkerID     string             `json:"worker_id"`
	// Human-facing display label for this worker.
	Label             string                  `json:"label"`
	WorkerRecordID    string                  `json:"worker_record_id,omitempty"`
	WorkerName        string                  `json:"worker_name,omitempty"`
	Round             int                     `json:"round,omitempty"`
	ResultHandle      string                  `json:"result_handle,omitempty"`
	ResultDisposition WorkerResultDisposition `json:"result_disposition,omitempty"`
	ShelveReason      string                  `json:"shelve_reason,omitempty"`
	ReviewOf          string                  `json:"review_of,omitempty"`
	ParkedReason      string                  `json:"parked_reason,omitempty"`
	ParkedUntilAt     string                  `json:"parked_until_at,omitempty"`
	Status            WorkerStatus            `json:"status"`
	AgentType         string                  `json:"agent_type,omitempty"`
	ChildSessionID    string                  `json:"child_session_id,omitempty"`
	ParentSessionID   string                  `json:"parent_session_id,omitempty"`
	// Worker assignment goal used for card titles.
	Brief                string                `json:"brief,omitempty"`
	MergeStatus          WorkerMergeStatus     `json:"merge_status,omitempty"`
	ToolLoopsUsed        int                   `json:"tool_loops_used,omitempty"`
	ToolCallsUsed        int                   `json:"tool_calls_used,omitempty"`
	TurnToolCalls        int                   `json:"turn_tool_calls,omitempty"`
	TurnToolsDone        int                   `json:"turn_tools_done,omitempty"`
	ContextUsage         *WorkerContextUsage   `json:"context_usage,omitempty"`
	WorkspaceKind        WorkerWorkspaceKind   `json:"workspace_kind,omitempty"`
	Scope                *TaskScope            `json:"scope,omitempty"`
	WorkspacePreparation *WorkspacePreparation `json:"workspace_preparation,omitempty"`
	Result               *WorkerResult         `json:"result,omitempty"`
	Failure              *WorkerFailure        `json:"failure,omitempty"`
	Error                string                `json:"error,omitempty"`
}

// WorkerEvidenceObligation
type WorkerEvidenceObligation struct {
	Kind         string   `json:"kind"`
	Status       string   `json:"status"`
	EvidenceRefs []string `json:"evidence_refs,omitempty"`
	Reason       string   `json:"reason,omitempty"`
}

// WorkerFailure Structured worker execute failure for Den (SSE worker topic and GET /v1/workers). Copy templates live in config/packs/painted-wolf/platform/host/user-notices.
type WorkerFailure struct {
	Code            string `json:"code,omitempty"`
	Title           string `json:"title,omitempty"`
	Message         string `json:"message,omitempty"`
	SuggestedAction string `json:"suggested_action,omitempty"`
	// Configured provider route affected by this failure.
	ProviderRoute string `json:"provider_route,omitempty"`
	// HTTP status reported by that provider's gateway, when available.
	UpstreamStatus int `json:"upstream_status,omitempty"`
	// Earliest time the worker may retry, in milliseconds since the Unix epoch.
	RetryNotBeforeMs int64          `json:"retry_not_before_ms,omitempty"`
	Actions          []NoticeAction `json:"actions,omitempty"`
	// Host-declared tier; always `non_catastrophic` on this surface.
	Tier NoticeTier `json:"tier,omitempty"`
	// Host-declared scope. A worker failure belongs to the session that spawned it.
	Scope NoticeScope `json:"scope,omitempty"`
	// Which declared resolution produced `tier`/`scope`.
	Resolution string `json:"resolution,omitempty"`
	// Policy refusal that prevented a settlement-admitted round from claiming.
	NextRefused WorkerRoundNextRefused `json:"next_refused,omitempty"`
}

// WorkerFindingDisposition
type WorkerFindingDisposition struct {
	// One-based position in the submitted findings array.
	SubmittedRow int    `json:"submitted_row"`
	Disposition  string `json:"disposition"`
	// One-based position in the full durable normalized findings array.
	RetainedRow int    `json:"retained_row,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// WorkerHistoryMessage
type WorkerHistoryMessage struct {
	Seq          int                     `json:"seq"`
	SenderRole   WorkerMessageSenderRole `json:"sender_role"`
	RoundOrdinal int                     `json:"round_ordinal,omitempty"`
	// Latest later round whose opening set carried this instruction.
	OpenedRound int    `json:"opened_round,omitempty"`
	Body        string `json:"body"`
	ArtifactRef string `json:"artifact_ref,omitempty"`
	NeedsReply  bool   `json:"needs_reply,omitempty"`
	// Earlier message numbers this message answers.
	ReplyTo []int `json:"reply_to,omitempty"`
	// Reply request state when needs_reply is true.
	ReplyState WorkerReplyState `json:"reply_state,omitempty"`
	// True exactly when read_at is present.
	Read      bool                   `json:"read"`
	ReadState WorkerMessageReadState `json:"read_state"`
	// When the recipient's model read the complete body; absent until read.
	ReadAt string `json:"read_at,omitempty"`
	// Why the message could not be shown whole when read_state is blocked.
	BlockedReason WorkerMessageBlockReason `json:"blocked_reason,omitempty"`
	CreatedAt     string                   `json:"created_at"`
}

// WorkerHistoryResponse
type WorkerHistoryResponse struct {
	WorkerID       string                 `json:"worker_id"`
	Name           string                 `json:"name"`
	AgentType      string                 `json:"agent_type"`
	Brief          string                 `json:"brief,omitempty"`
	ChildSessionID string                 `json:"child_session_id,omitempty"`
	State          WorkerState            `json:"state"`
	Reason         WorkerStateReason      `json:"reason,omitempty"`
	Rounds         []WorkerHistoryRound   `json:"rounds"`
	Messages       []WorkerHistoryMessage `json:"messages"`
	Before         int                    `json:"before,omitempty"`
	BeforeRound    int                    `json:"before_round,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WorkerHistoryResponse) MarshalJSON() ([]byte, error) {
	type wire WorkerHistoryResponse
	value := wire(v)
	if value.Rounds == nil {
		value.Rounds = []WorkerHistoryRound{}
	}
	if value.Messages == nil {
		value.Messages = []WorkerHistoryMessage{}
	}
	return literaljson.Marshal(value)
}

// WorkerHistoryRound
type WorkerHistoryRound struct {
	Ordinal int `json:"ordinal"`
	// Worker job identity for this round.
	WorkerID            string                  `json:"worker_id"`
	Status              WorkerStatus            `json:"status,omitempty"`
	InstructionFirstSeq int                     `json:"instruction_first_seq,omitempty"`
	InstructionLastSeq  int                     `json:"instruction_last_seq,omitempty"`
	ResultHandle        string                  `json:"result_handle,omitempty"`
	ResultDisposition   WorkerResultDisposition `json:"result_disposition,omitempty"`
	ShelveReason        string                  `json:"shelve_reason,omitempty"`
	// Whether the round changed files. Absent when the result or its change history is unknown.
	Changed      *bool  `json:"changed,omitempty"`
	CheckpointID string `json:"checkpoint_id,omitempty"`
	ReviewOf     string `json:"review_of,omitempty"`
	// The worker's standing brief when this round was admitted, after any change the admission made. Absent when none was recorded.
	Brief     string               `json:"brief,omitempty"`
	StartedBy WorkerRoundStartedBy `json:"started_by,omitempty"`
	// The round ordinal admitted in this round's settlement. Absent when none was admitted.
	NextRound int `json:"next_round,omitempty"`
	// Why a round called for at settlement was not admitted. Absent when none was refused.
	NextRefused WorkerRoundNextRefused `json:"next_refused,omitempty"`
	// Folder that still has the changes of this ended round, because they could not be saved for landing yet.
	KeptWorkspace string             `json:"kept_workspace,omitempty"`
	Result        *WorkerResult      `json:"result,omitempty"`
	Failure       *WorkerFailure     `json:"failure,omitempty"`
	WorkerSummary *WorkerSummaryMeta `json:"worker_summary,omitempty"`
	CreatedAt     string             `json:"created_at"`
	SettledAt     string             `json:"settled_at,omitempty"`
}

// WorkerJobChangedFile One overlay-modified file, addressed by root.
type WorkerJobChangedFile struct {
	// Attached root the path belongs to; two roots may share a relative path
	RootID string `json:"root_id"`
	// Root-relative path (slash-separated)
	Path string         `json:"path"`
	Op   SourceChangeOp `json:"op"`
}

// WorkerJobChangesResponse Files a worker job has changed on its own overlay. These have not landed
// on the project roots — the coordinator lands them,
// and only then do they appear on the project's change lens.
type WorkerJobChangesResponse struct {
	Files []WorkerJobChangedFile `json:"files"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WorkerJobChangesResponse) MarshalJSON() ([]byte, error) {
	type wire WorkerJobChangesResponse
	value := wire(v)
	if value.Files == nil {
		value.Files = []WorkerJobChangedFile{}
	}
	return literaljson.Marshal(value)
}

// WorkerListResponse
type WorkerListResponse struct {
	NextCursor string       `json:"next_cursor,omitempty"`
	Workers    []WorkerTask `json:"workers"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WorkerListResponse) MarshalJSON() ([]byte, error) {
	type wire WorkerListResponse
	value := wire(v)
	if value.Workers == nil {
		value.Workers = []WorkerTask{}
	}
	return literaljson.Marshal(value)
}

// WorkerMissingWork Changes that may be missing from a worker's workspace after an interruption.
type WorkerMissingWork struct {
	// Changed paths that were not saved when the round was interrupted.
	Paths        []string `json:"paths,omitempty"`
	PathsOmitted int      `json:"paths_omitted,omitempty"`
	// Some or all of the paths could not be determined.
	PathsUnknown bool `json:"paths_unknown,omitempty"`
	// Whether changes are missing could not be read.
	Unread bool `json:"unread,omitempty"`
	// Local folders that hold copies of the unsaved changes.
	Folders []string `json:"folders,omitempty"`
}

// WorkerPolicyFeedback Policy feedback frozen when the worker report was evaluated; retained through queue persistence and parent delivery.
type WorkerPolicyFeedback struct {
	Code    string            `json:"code"`
	Effect  string            `json:"effect"`
	Copy    map[string]string `json:"copy"`
	Details map[string]any    `json:"details,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WorkerPolicyFeedback) MarshalJSON() ([]byte, error) {
	type wire WorkerPolicyFeedback
	value := wire(v)
	if value.Copy == nil {
		value.Copy = map[string]string{}
	}
	return literaljson.Marshal(value)
}

// WorkerPromotePathStatus
type WorkerPromotePathStatus struct {
	Path      string                   `json:"path"`
	Status    WorkerPromotePathOutcome `json:"status"`
	Reason    string                   `json:"reason,omitempty"`
	HunkCount int                      `json:"hunk_count,omitempty"`
	// Handles of pending results that also change this path or a containing or contained entry.
	OverlapOverlayIDs []string                  `json:"overlap_overlay_ids,omitempty"`
	ConflictTier      WorkerPromoteConflictTier `json:"conflict_tier,omitempty"`
}

// WorkerReportAcceptance Host-accepted worker report retained with its successful submitting invocation.
type WorkerReportAcceptance struct {
	// Worker job whose observations and coverage were validated.
	WorkerID  string                  `json:"worker_id"`
	Report    *WorkerCompletionReport `json:"report"`
	Grounding *CitationGrounding      `json:"grounding"`
}

// WorkerResult
type WorkerResult struct {
	Summary          string                  `json:"summary,omitempty"`
	CompletionReport *WorkerCompletionReport `json:"completion_report,omitempty"`
	ChangeReport     *WorkerChangeReport     `json:"change_report,omitempty"`
	Grounding        *CitationGrounding      `json:"grounding,omitempty"`
	Response         string                  `json:"response,omitempty"`
	Status           string                  `json:"status,omitempty"`
	HintCode         string                  `json:"hint_code,omitempty"`
	// Host-recorded origin of the result.
	Provenance WorkerResultProvenance `json:"provenance,omitempty"`
	// Round ordinal admitted in this round's settlement. Absent when none was.
	NextRound int `json:"next_round,omitempty"`
	// Why a round called for at settlement was not admitted. Absent when none was refused.
	NextRefused    WorkerRoundNextRefused `json:"next_refused,omitempty"`
	PolicyFeedback *WorkerPolicyFeedback  `json:"policy_feedback,omitempty"`
	// The host evaluated the worker report at closeout; delivery evaluates a result that was not.
	ReportEvaluated bool `json:"report_evaluated,omitempty"`
	// Why the changes of this round could not be saved for landing when it ended.
	UnsavedChanges string `json:"unsaved_changes,omitempty"`
	// Parts of a failed or stopped worker's stored record that could not be read when its round ended.
	UnreadFacts []string `json:"unread_facts,omitempty"`
}

// WorkerResultBriefingTarget
type WorkerResultBriefingTarget struct {
	// Settled worker round result handle.
	ResultHandle string `json:"result_handle"`
}

// WorkerSummaryMeta
type WorkerSummaryMeta struct {
	SourceContext  *SourceContext `json:"source_context,omitempty"`
	DelegationID   string         `json:"delegation_id,omitempty"`
	LegID          string         `json:"leg_id,omitempty"`
	WorkerRecordID string         `json:"worker_record_id,omitempty"`
	WorkerName     string         `json:"worker_name,omitempty"`
	Round          int            `json:"round,omitempty"`
	// Round ordinal admitted in this round's settlement. Absent when none was.
	NextRound int `json:"next_round,omitempty"`
	// Why a round called for at settlement was not admitted. Absent when none was refused.
	NextRefused  WorkerRoundNextRefused `json:"next_refused,omitempty"`
	ResultHandle string                 `json:"result_handle,omitempty"`
	ReviewOf     string                 `json:"review_of,omitempty"`
	WorkerID     string                 `json:"worker_id"`
	// Absent for a worker cancelled before it started a session.
	ChildSessionID  string                 `json:"child_session_id,omitempty"`
	AgentType       string                 `json:"agent_type"`
	Status          WorkerSummaryStatus    `json:"status"`
	Grounding       *CitationGrounding     `json:"grounding,omitempty"`
	DecisionRequest *WorkerDecisionRequest `json:"decision_request,omitempty"`
	// Structured worker completion block.
	Envelope string `json:"envelope"`
}

// WorkerUnknownOverlap Pending results whose changes or handles could not be determined.
type WorkerUnknownOverlap struct {
	// The pending results could not be listed. No count is available.
	ListUnread bool     `json:"list_unread,omitempty"`
	Workers    []string `json:"workers,omitempty"`
	// Worker names in the full result that were left out of this summary.
	WorkersOmitted int `json:"workers_omitted,omitempty"`
	// Results without an available name or handle.
	UnnamedCount int `json:"unnamed_count,omitempty"`
}

// WorkerWorkspaceChangeSummary Summary of changed and deleted files in a disclosed worker workspace.
type WorkerWorkspaceChangeSummary struct {
	Changed int `json:"changed"`
	Deleted int `json:"deleted"`
	// Changed paths that could not be mapped to any captured root.
	UnmappedChanges int `json:"unmapped_changes,omitempty"`
}

// WorkerWorkspaceDescriptor Summary of one worker's own copy of the project in a session family.
type WorkerWorkspaceDescriptor struct {
	WorkspaceKey string `json:"workspace_key"`
	// Name people see for this workspace; the host derives it from the worker's name, agent type, or key.
	Label          string `json:"label"`
	WorkerRecordID string `json:"worker_record_id,omitempty"`
	// Preparation number within this workspace (zero if unrecorded), stable across restores while incarnation identifies the open folder.
	Preparation int64 `json:"preparation"`
	// Job bound to this preparation. Absent when no job has used it.
	BindingJobID       string                        `json:"binding_job_id,omitempty"`
	WorkerName         string                        `json:"worker_name,omitempty"`
	AgentType          string                        `json:"agent_type,omitempty"`
	Brief              string                        `json:"brief,omitempty"`
	State              WorkerWorkspaceState          `json:"state"`
	Incarnation        string                        `json:"incarnation,omitempty"`
	Roots              []WorkerWorkspaceRoot         `json:"roots"`
	ChangeSummary      *WorkerWorkspaceChangeSummary `json:"change_summary,omitempty"`
	ChangesUnavailable bool                          `json:"changes_unavailable,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WorkerWorkspaceDescriptor) MarshalJSON() ([]byte, error) {
	type wire WorkerWorkspaceDescriptor
	value := wire(v)
	if value.Roots == nil {
		value.Roots = []WorkerWorkspaceRoot{}
	}
	return literaljson.Marshal(value)
}

// WorkerWorkspaceRoot
type WorkerWorkspaceRoot struct {
	CapturedRootID string `json:"captured_root_id"`
	Label          string `json:"label"`
	IsPrimary      bool   `json:"is_primary"`
	// Display prefix for Copy path ("", or "@label/" for non-primary roots), matching projectroot.DisplayPath.
	DisplayPrefix string `json:"display_prefix,omitempty"`
}

// WorkflowBoundaryMeta
type WorkflowBoundaryMeta struct {
	Event           string `json:"event"`
	WorkflowID      string `json:"workflow_id,omitempty"`
	WorkflowVersion string `json:"workflow_version,omitempty"`
	Phase           string `json:"phase,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// WorkflowControlRequest
type WorkflowControlRequest struct {
	ExpectedRevision int64  `json:"expected_revision"`
	Reason           string `json:"reason,omitempty"`
}

// WorkflowEvent
type WorkflowEvent struct {
	Event         WorkflowEventKind `json:"event,omitempty"`
	WorkflowID    string            `json:"workflow_id,omitempty"`
	WorkflowRunID string            `json:"workflow_run_id,omitempty"`
	// Authoritative run state at publication, in the same enriched shape the
	// run endpoints return. Present on every run transition, so a client
	// applies the run from the stream rather than a refetch that races the
	// `message` rows naming it. Absent on events that are not a run
	// transition (persisted manifest, gate pending).
	Run *WorkflowRun `json:"run,omitempty"`
	// The record of `workflow_run_id` cannot be read, so the event carries no run. What a client knows of the run is its last known state; an event with the run follows once it can be read.
	RunUnread         bool                  `json:"run_unread,omitempty"`
	PreviousPhase     string                `json:"previous_phase,omitempty"`
	Phase             string                `json:"phase,omitempty"`
	Status            string                `json:"status,omitempty"`
	BranchInstruction string                `json:"branch_instruction,omitempty"`
	Guidance          []ScanGuidanceSummary `json:"guidance,omitempty"`
	Path              string                `json:"path,omitempty"`
	Version           string                `json:"version,omitempty"`
	CreatedBy         string                `json:"created_by,omitempty"`
}

// WorkflowExplainFullPass The full scan pass the phase requested or joined, read from the project's security overview.
type WorkflowExplainFullPass struct {
	AssessmentID string `json:"assessment_id"`
	ProjectID    string `json:"project_id"`
	// The attached folder the pass scans; absent for the project's primary folder.
	RootID string `json:"root_id,omitempty"`
}

// WorkflowExplainMeta A host-written note that says what a phase the host holds is doing. The text is the manifest's; progress names the live record the phase waits on.
type WorkflowExplainMeta struct {
	PhaseID string `json:"phase_id"`
	// One line, shown as the chicklet title.
	Summary  string                   `json:"summary"`
	Body     string                   `json:"body"`
	Progress *WorkflowExplainProgress `json:"progress,omitempty"`
}

// WorkflowExplainProgress The records whose progress the note shows. Absent when the phase waits on nothing with progress to show.
type WorkflowExplainProgress struct {
	FullPass *WorkflowExplainFullPass `json:"full_pass,omitempty"`
	Topology *WorkflowExplainTopology `json:"topology,omitempty"`
}

// WorkflowExplainTopology The topology stages the phase binds; their legs are read from the run's `ui.topology_legs`.
type WorkflowExplainTopology struct {
	Stages []string `json:"stages"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WorkflowExplainTopology) MarshalJSON() ([]byte, error) {
	type wire WorkflowExplainTopology
	value := wire(v)
	if value.Stages == nil {
		value.Stages = []string{}
	}
	return literaljson.Marshal(value)
}

// WorkflowFailure
type WorkflowFailure struct {
	// Stable machine-readable terminal failure code. `REPORT_NOT_ACCEPTED` ends a run whose report still failed the host's document check when its repairs ran out; the report is stored with its defects and stays downloadable.
	Code      string `json:"code"`
	Message   string `json:"message"`
	Phase     string `json:"phase,omitempty"`
	Stage     string `json:"stage,omitempty"`
	Retryable bool   `json:"retryable"`
}

// WorkflowFeedbackMeta
type WorkflowFeedbackMeta struct {
	// The workflow phase that asked; absent for a worker's decision
	PhaseID string `json:"phase_id,omitempty"`
	// Card question shown to the user: one decision (prefer choice options); markdown OK for brief context; host-capped at 800 Unicode code points so the prompt fits the 12rem composer-dock prompt area without scrolling.
	Prompt       string               `json:"prompt"`
	ResponseType FeedbackResponseType `json:"response_type"`
	Options      []string             `json:"options,omitempty"`
	AllowOther   bool                 `json:"allow_other,omitempty"`
	Answer       string               `json:"answer,omitempty"`
	// user when a person closes the card; coordinator when the coordinator answers a worker's decision
	ResolvedBy string `json:"resolved_by,omitempty"`
	// The person who closed the card; present when resolved_by is user
	ResolvedByPersonID string `json:"resolved_by_person_id,omitempty"`
	// Optional session-tree VisualArtifact shown on the feedback card (single review/clarify)
	ArtifactID string `json:"artifact_id,omitempty"`
	// Compare preference — 2–4 session-tree visuals labeled A… by order
	ArtifactIDs []string `json:"artifact_ids,omitempty"`
	// clarify = scope; review = judge one visual; compare = preference among artifact_ids
	Purpose string           `json:"purpose,omitempty"`
	Secret  *SecretInputMeta `json:"secret,omitempty"`
}

// WorkflowListResponse
type WorkflowListResponse struct {
	Workflows []WorkflowSummary `json:"workflows"`
	// Rejected workflow manifests keyed by their source path, with all validation diagnostics retained.
	Excluded map[string]ExcludedWorkflow `json:"excluded,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WorkflowListResponse) MarshalJSON() ([]byte, error) {
	type wire WorkflowListResponse
	value := wire(v)
	if value.Workflows == nil {
		value.Workflows = []WorkflowSummary{}
	}
	return literaljson.Marshal(value)
}

// WorkflowPresetSummary
type WorkflowPresetSummary struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Trigger     string `json:"trigger,omitempty"`
}

// WorkflowRequestSpec
type WorkflowRequestSpec struct {
	Cadence  string `json:"cadence"`
	Question string `json:"question"`
	Default  string `json:"default,omitempty"`
}

// WorkflowRequestState
type WorkflowRequestState struct {
	Cadence  string `json:"cadence"`
	Status   string `json:"status"`
	Text     string `json:"text,omitempty"`
	Source   string `json:"source,omitempty"`
	Sequence int    `json:"sequence,omitempty"`
}

// WorkflowRun
type WorkflowRun struct {
	ID              string  `json:"id"`
	SessionID       string  `json:"session_id"`
	ProjectID       string  `json:"project_id,omitempty"`
	ParentRunID     *string `json:"parent_run_id,omitempty"`
	WorkflowID      string  `json:"workflow_id"`
	WorkflowVersion string  `json:"workflow_version"`
	// Catalog attach policy for this run's manifest, persisted with the run.
	// `session_create` marks the ambient-capable recipe; ambient root also requires no parent_run_id.
	AttachPolicy string            `json:"attach_policy,omitempty"`
	Status       WorkflowRunStatus `json:"status"`
	// Monotonic mutable-state revision for stale-command rejection.
	Revision     int64  `json:"revision"`
	CurrentPhase string `json:"current_phase"`
	// Project-relative path under the overlay blueprints/ directory
	BlueprintPath  string           `json:"blueprint_path,omitempty"`
	PauseReason    string           `json:"pause_reason,omitempty"`
	Failure        *WorkflowFailure `json:"failure,omitempty"`
	StartMessageID string           `json:"start_message_id,omitempty"`
	EndMessageID   string           `json:"end_message_id,omitempty"`
	CreatedAt      time.Time        `json:"created_at"`
	UpdatedAt      time.Time        `json:"updated_at"`
	PausedAt       *time.Time       `json:"paused_at,omitempty"`
	CompletedAt    *time.Time       `json:"completed_at,omitempty"`
	UI             *WorkflowRunUi   `json:"ui,omitempty"`
	// Outcome of the continuing action that produced this response.
	ContinuationID string `json:"continuation_id,omitempty"`
}

// WorkflowRunObligation
type WorkflowRunObligation struct {
	// Registered obligation kind, e.g. "scan".
	Kind string `json:"kind"`
	// off, complete, and failed settle the gate; empty means no tracked work.
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	// Kind-specific progress counters.
	Detail map[string]any `json:"detail,omitempty"`
}

// WorkflowRunPage Stable newest-first keyset page of workflow-run history.
type WorkflowRunPage struct {
	Runs []WorkflowRun `json:"runs"`
	// Opaque cursor for the next older page, bound to this session and status filter.
	NextCursor string `json:"next_cursor,omitempty"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WorkflowRunPage) MarshalJSON() ([]byte, error) {
	type wire WorkflowRunPage
	value := wire(v)
	if value.Runs == nil {
		value.Runs = []WorkflowRun{}
	}
	return literaljson.Marshal(value)
}

// WorkflowRunUi
type WorkflowRunUi struct {
	// Selected workflow definition, including versions retired from the start catalog.
	Definition *WorkflowSummary `json:"definition,omitempty"`
	// Host-projected activity label from the active workflow manifest phase.
	CurrentPhaseLabel     string `json:"current_phase_label"`
	HumanApprovalAwaiting bool   `json:"human_approval_awaiting,omitempty"`
	// What the current Blueprint still needs before it can be approved. Absent when nothing is missing, or when the phase asks for no approval.
	BlueprintMissing []string              `json:"blueprint_missing,omitempty"`
	Request          *WorkflowRequestSpec  `json:"request,omitempty"`
	RequestState     *WorkflowRequestState `json:"request_state,omitempty"`
	// Host-authorized document download after the workflow stored its enabled report and reached a terminal state: an accepted report completes the run, and one the host did not accept fails it with `REPORT_NOT_ACCEPTED`.
	ReportAvailable bool `json:"report_available,omitempty"`
	// The current phase is the workflow's last. A run rests here with status still "running" until the next advance finds no target, so a client that paints activity from the phase label must stop when this is true.
	PhaseTerminal bool `json:"phase_terminal,omitempty"`
	// The run waits because this part of its data cannot be read: its own state or its workers. Absent once a read works again. The run can be canceled meanwhile.
	WaitsForUnread  string           `json:"waits_for_unread,omitempty"`
	PlanRevisionAt  *time.Time       `json:"plan_revision_at,omitempty"`
	PendingFeedback *PendingFeedback `json:"pending_feedback,omitempty"`
	// Human-actor choice leaves on the current phase (manifest order). Coordinator-only edges are omitted. armed reflects optional when: readiness.
	ChoiceTransitions []ChoiceTransitionUi `json:"choice_transitions,omitempty"`
	// Run-scoped status for the current phase's host obligations.
	PhaseObligations []WorkflowRunObligation `json:"phase_obligations,omitempty"`
	// Every leg the run's topology plans for its bound phases, in topology order, with the status of its dispatched worker; a leg not yet dispatched is pending.
	TopologyLegs []WorkflowTopologyLeg `json:"topology_legs,omitempty"`
}

// WorkflowSummary
type WorkflowSummary struct {
	// The workflow entry phase requires Agent mode.
	RequiresAgent  bool                 `json:"requires_agent,omitempty"`
	ID             string               `json:"id"`
	Version        string               `json:"version"`
	Name           string               `json:"name"`
	Description    string               `json:"description,omitempty"`
	Trigger        string               `json:"trigger,omitempty"`
	Request        *WorkflowRequestSpec `json:"request,omitempty"`
	InitialPosture string               `json:"initial_posture,omitempty"`
	// Optional topology id under config/topologies/ for orchestrated pipeline runs
	Topology string `json:"topology,omitempty"`
	// Semantic glyph name for launcher tiles (e.g. route, radar, shield)
	Icon string `json:"icon,omitempty"`
	// Surfaces this workflow as a quick-start tile in the new-session launcher
	Featured bool `json:"featured,omitempty"`
	// Workflow operates on an attached repo; launcher disables it for rootless draft sessions
	RequiresRepo bool `json:"requires_repo,omitempty"`
	// Manifest declares a blueprint block; surfaces in the Blueprints zone workflow launcher
	SupportsBlueprints bool `json:"supports_blueprints,omitempty"`
	// Opted-in workflow yields a downloadable grounded PDF report for completed runs
	ReportEnabled bool                    `json:"report_enabled,omitempty"`
	Phases        []string                `json:"phases,omitempty"`
	Presets       []WorkflowPresetSummary `json:"presets,omitempty"`
	Scope         WorkflowScope           `json:"scope,omitempty"`
}

// WorkflowTemplateListResponse
type WorkflowTemplateListResponse struct {
	Templates []WorkflowTemplateSummary `json:"templates"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WorkflowTemplateListResponse) MarshalJSON() ([]byte, error) {
	type wire WorkflowTemplateListResponse
	value := wire(v)
	if value.Templates == nil {
		value.Templates = []WorkflowTemplateSummary{}
	}
	return literaljson.Marshal(value)
}

// WorkflowTemplateParameter
type WorkflowTemplateParameter struct {
	Type     string `json:"type"`
	Required bool   `json:"required,omitempty"`
	Default  any    `json:"default,omitempty"`
}

// WorkflowTemplateSummary
type WorkflowTemplateSummary struct {
	ID          string                               `json:"id"`
	Description string                               `json:"description"`
	Parameters  map[string]WorkflowTemplateParameter `json:"parameters"`
}

// MarshalJSON encodes each required array or map that is nil as empty.
func (v WorkflowTemplateSummary) MarshalJSON() ([]byte, error) {
	type wire WorkflowTemplateSummary
	value := wire(v)
	if value.Parameters == nil {
		value.Parameters = map[string]WorkflowTemplateParameter{}
	}
	return literaljson.Marshal(value)
}

// WorkflowTopologyLeg
type WorkflowTopologyLeg struct {
	// Stable within the run; a pipeline stage's name, or a fan-out subtask's position as `subtask-<n>`.
	ID string `json:"id"`
	// The topology stage a phase binds; every fan-out subtask belongs to stage `fan_out`.
	Stage   string `json:"stage"`
	PhaseID string `json:"phase_id"`
	// The topology's label for the leg.
	Label  string    `json:"label"`
	Status LegStatus `json:"status"`
	// Ids of legs whose output this leg takes as input.
	WaitsFor []string `json:"waits_for,omitempty"`
}

// WorkspacePreparation
type WorkspacePreparation struct {
	Strategy WorkspaceProvisionStrategy `json:"strategy,omitempty"`
	Stage    string                     `json:"stage"`
	Files    int64                      `json:"files"`
	Bytes    int64                      `json:"bytes"`
	// Logical regular-file bytes when a source survey has completed
	TotalBytes int64 `json:"total_bytes,omitempty"`
	// Files, directories and links when a source survey has completed
	TotalEntries int64 `json:"total_entries,omitempty"`
	// Source entries this user could not read, left out of the branch
	UnreadableEntries int64                      `json:"unreadable_entries,omitempty"`
	NotClonableReason WorkspaceNotClonableReason `json:"not_clonable_reason,omitempty"`
}

// GetProjectSourceRawImageMediaTypes lists the binary image formats returned by getProjectSourceRaw.
func GetProjectSourceRawImageMediaTypes() []string {
	return []string{"image/avif", "image/bmp", "image/gif", "image/jpeg", "image/png", "image/svg+xml", "image/vnd.microsoft.icon", "image/webp", "image/x-icon"}
}

// DefaultWorkflowID is the workflow_id that runs a standing watch with the chat's default workflow. A watch that targets an existing chat always uses it.
const DefaultWorkflowID = "default"

// Bounds declared by the schemas marked x-export-bounds.
const (
	UpdateBlueprintRequestTitleMinLength              = 1
	UpdateBlueprintRequestTitleMaxLength              = 120
	UpdateProviderRequestLabelMaxLength               = 64
	UpdateProviderRequestMaxConcurrentRequestsMin     = 1
	WatchCalendarScheduleDaysMinItems                 = 1
	WatchCalendarScheduleDaysMaxItems                 = 7
	WatchCalendarScheduleTimesMinItems                = 1
	WatchCalendarScheduleTimesMaxItems                = 8
	WatchConditionCursorMin                           = 0
	WatchConditionURLMinLength                        = 1
	WatchConditionHostMinLength                       = 1
	WatchConditionPortMin                             = 1
	WatchConditionPortMax                             = 65535
	WatchConditionTimeZoneMinLength                   = 1
	WatchConditionDelayMsMin                          = 1
	WatchConditionEveryMinutesMin                     = 15
	WatchConditionEveryMinutesMax                     = 10080
	WatchConditionRefMinLength                        = 1
	AgentStandingDraftNameMinLength                   = 1
	AgentStandingDraftNameMaxLength                   = 80
	AgentStandingDraftPromptMinLength                 = 1
	AgentStandingDraftPromptMaxLength                 = 8000
	AgentWatchConditionsMinItems                      = 1
	AgentWatchConditionsMaxItems                      = 8
	AgentWatchRevisionMin                             = 1
	CreateStandingWatchRequestNameMinLength           = 1
	CreateStandingWatchRequestNameMaxLength           = 80
	CreateStandingWatchRequestPromptMinLength         = 1
	CreateStandingWatchRequestPromptMaxLength         = 8000
	CreateStandingWatchRequestConditionsMinItems      = 1
	CreateStandingWatchRequestConditionsMaxItems      = 8
	CreateStandingWatchRequestMinGapMinutesMin        = 15
	CreateStandingWatchRequestMinGapMinutesMax        = 1440
	CreateStandingWatchRequestRunSpendLimitNanoUsdMin = 100000000
	CreateStandingWatchRequestRunSpendLimitNanoUsdMax = 100000000000
	CreateStandingWatchRequestDailyRunCapMin          = 1
	CreateStandingWatchRequestDailyRunCapMax          = 96
	CreateStandingWatchRequestTimeZoneMinLength       = 1
	UpdateSessionRequestTitleMinLength                = 1
	UpdateSessionRequestTitleMaxLength                = 80
	UpdateSessionRequestPinPositionMin                = 1
	UpdateProjectRootRequestLabelMinLength            = 1
	UpdateProjectRootRequestLabelMaxLength            = 64
)
