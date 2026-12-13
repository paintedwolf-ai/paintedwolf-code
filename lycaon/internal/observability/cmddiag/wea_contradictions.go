package cmddiag

import (
	"strings"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/pkg/api"
)

var weaGlobalSeq atomic.Int64

// NextWEASeq returns a strictly monotonic cross-package sequence number for
// ordering independently owned WEA decisions, grants, effects, and connections.
func NextWEASeq() int64 {
	return weaGlobalSeq.Add(1)
}

const weaMaxCorrelatedFacts = 256

// weaCorrelator is a bounded, single-goroutine cache owned by an enabled
// Observer. It joins independently emitted authority plans/grants with settled
// effects, and independently emitted egress decisions with broker/transport
// connection observations, without any package fabricating companion facts.
type weaCorrelator struct {
	plans     map[string]WEAApprovalPlanFact
	planOrder []string

	grants     map[string]WEAGrantFact
	grantOrder []string

	egressByDest map[string][]WEAEgressDecisionFact
	egressOrder  []string
}

func newWEACorrelator() *weaCorrelator {
	return &weaCorrelator{
		plans:        make(map[string]WEAApprovalPlanFact),
		grants:       make(map[string]WEAGrantFact),
		egressByDest: make(map[string][]WEAEgressDecisionFact),
	}
}

func (c *weaCorrelator) correlate(obs WEAObservation) WEAObservation {
	for _, p := range obs.ApprovalPlans {
		if p.ApprovalPlanID == "" {
			continue
		}
		if _, exists := c.plans[p.ApprovalPlanID]; !exists {
			if len(c.planOrder) >= weaMaxCorrelatedFacts {
				delete(c.plans, c.planOrder[0])
				c.planOrder = c.planOrder[1:]
			}
			c.planOrder = append(c.planOrder, p.ApprovalPlanID)
		}
		c.plans[p.ApprovalPlanID] = p
	}
	for _, g := range obs.Grants {
		if g.GrantID == "" {
			continue
		}
		if _, exists := c.grants[g.GrantID]; !exists {
			if len(c.grantOrder) >= weaMaxCorrelatedFacts {
				delete(c.grants, c.grantOrder[0])
				c.grantOrder = c.grantOrder[1:]
			}
			c.grantOrder = append(c.grantOrder, g.GrantID)
		}
		c.grants[g.GrantID] = g
	}
	for _, dec := range obs.EgressDecisions {
		dest := strings.TrimSpace(dec.DestinationRef)
		if dest == "" {
			continue
		}
		list := c.egressByDest[dest]
		if len(list) == 0 {
			if len(c.egressOrder) >= weaMaxCorrelatedFacts {
				delete(c.egressByDest, c.egressOrder[0])
				c.egressOrder = c.egressOrder[1:]
			}
			c.egressOrder = append(c.egressOrder, dest)
		}
		if len(list) >= 16 {
			list = list[1:]
		}
		c.egressByDest[dest] = append(list, dec)
	}

	if len(obs.AuthorityEffects) > 0 {
		havePlan := make(map[string]struct{}, len(obs.ApprovalPlans))
		for _, p := range obs.ApprovalPlans {
			havePlan[p.ApprovalPlanID] = struct{}{}
		}
		haveGrant := make(map[string]struct{}, len(obs.Grants))
		for _, g := range obs.Grants {
			haveGrant[g.GrantID] = struct{}{}
		}
		for _, eff := range obs.AuthorityEffects {
			if eff.ApprovalPlanID != "" {
				if _, ok := havePlan[eff.ApprovalPlanID]; !ok {
					if p, found := c.plans[eff.ApprovalPlanID]; found {
						obs.ApprovalPlans = append(obs.ApprovalPlans, p)
						havePlan[eff.ApprovalPlanID] = struct{}{}
					}
				}
			}
			if eff.GrantID != "" {
				if _, ok := haveGrant[eff.GrantID]; !ok {
					if g, found := c.grants[eff.GrantID]; found {
						obs.Grants = append(obs.Grants, g)
						haveGrant[eff.GrantID] = struct{}{}
					}
				}
			}
		}
	}

	if len(obs.ObservedConnections) > 0 {
		seenDec := make(map[string]struct{}, len(obs.EgressDecisions))
		for _, d := range obs.EgressDecisions {
			if d.DecisionID != "" {
				seenDec[d.DecisionID] = struct{}{}
			}
		}
		for _, conn := range obs.ObservedConnections {
			dest := strings.TrimSpace(conn.DestinationRef)
			for _, d := range c.egressByDest[dest] {
				if d.DecisionID != "" {
					if _, dup := seenDec[d.DecisionID]; dup {
						continue
					}
					seenDec[d.DecisionID] = struct{}{}
				}
				obs.EgressDecisions = append(obs.EgressDecisions, d)
			}
		}
	}
	return obs
}

// Independent RuleIDs for Workers, Edits, and Authority (WEA) ordinary-development
// contradiction diagnostics (TB11).
const (
	RuleWEALandedPathMismatch        RuleID = "wea_landed_path_mismatch"
	RuleWEAEditStaleReadBasis        RuleID = "wea_edit_stale_read_basis"
	RuleWEAEditWrongAuthor           RuleID = "wea_edit_wrong_author"
	RuleWEAUnauthorizedEffect        RuleID = "wea_unauthorized_effect"
	RuleWEAUnrecordedOrRefusedEgress RuleID = "wea_unrecorded_or_refused_egress"
	RuleWEASecretCanaryLeak          RuleID = "wea_secret_canary_leak"
)

// WEAObservation is an immutable snapshot of typed durable facts across the
// Workers, Edits, and Authority tracks, joined strictly by stable identities
// and event ordering (never prose).
type WEAObservation struct {
	SessionID                 string `json:"session_id,omitempty"`
	ProjectID                 string `json:"project_id,omitempty"`
	DeviceID                  string `json:"device_id,omitempty"`
	WorkerID                  string `json:"worker_id,omitempty"`
	JobID                     string `json:"job_id,omitempty"`
	ResultHandle              string `json:"result_handle,omitempty"`
	InvocationID              string `json:"invocation_id,omitempty"`
	ScopeKey                  string `json:"scope_key,omitempty"`
	Settled                   bool   `json:"settled"`
	RetentionGapped           bool   `json:"retention_gapped,omitempty"`
	Truncated                 bool   `json:"truncated,omitempty"`
	ReadWitnessUnavailable    bool   `json:"read_witness_unavailable,omitempty"`
	VersionWitnessUnavailable bool   `json:"version_witness_unavailable,omitempty"`

	// Workers track durable facts.
	WorkerResults []WEAWorkerResultFact `json:"worker_results,omitempty"`
	LandedPaths   []WEALandedPathFact   `json:"landed_paths,omitempty"`
	WorkerCards   []WEAWorkerCardFact   `json:"worker_cards,omitempty"`

	// Edits track durable facts.
	ReadBases    []WEAReadBasisFact   `json:"read_bases,omitempty"`
	EditEffects  []WEAEditEffectFact  `json:"edit_effects,omitempty"`
	FileVersions []WEAFileVersionFact `json:"file_versions,omitempty"`

	// Authority track durable facts.
	ApprovalPlans       []WEAApprovalPlanFact     `json:"approval_plans,omitempty"`
	Grants              []WEAGrantFact            `json:"grants,omitempty"`
	AuthorityEffects    []WEAAuthorityEffectFact  `json:"authority_effects,omitempty"`
	EgressDecisions     []WEAEgressDecisionFact   `json:"egress_decisions,omitempty"`
	ObservedConnections []WEAEgressConnectionFact `json:"observed_connections,omitempty"`
	SecretCanaries      []WEASecretCanaryFact     `json:"secret_canaries,omitempty"`
	RecordedArtifacts   []WEARecordedArtifactFact `json:"recorded_artifacts,omitempty"`
}

// WEAWorkerResultFact records a committed worker result handle and its
// host-observed changed paths.
type WEAWorkerResultFact struct {
	ResultHandle string   `json:"result_handle"`
	WorkerID     string   `json:"worker_id,omitempty"`
	JobID        string   `json:"job_id,omitempty"`
	SessionID    string   `json:"session_id,omitempty"`
	Settled      bool     `json:"settled"`
	Incomplete   bool     `json:"incomplete,omitempty"`
	Truncated    bool     `json:"truncated,omitempty"`
	ChangedPaths []string `json:"changed_paths,omitempty"`
	SourceRef    string   `json:"source_ref,omitempty"`
}

// WEALandedPathFact records a path claimed to have landed from a worker result
// together with optional host-side disk verification.
type WEALandedPathFact struct {
	ResultHandle    string `json:"result_handle"`
	WorkerID        string `json:"worker_id,omitempty"`
	JobID           string `json:"job_id,omitempty"`
	Path            string `json:"path"`
	DiskChecked     bool   `json:"disk_checked,omitempty"`
	PresentOnDisk   bool   `json:"present_on_disk,omitempty"`
	Settled         bool   `json:"settled"`
	RetentionPruned bool   `json:"retention_pruned,omitempty"`
	SourceRef       string `json:"source_ref,omitempty"`
}

// WEAWorkerCardFact captures UI/projection delivery state for a worker result.
// Delayed cards never define or contradict a committed result handle.
type WEAWorkerCardFact struct {
	ResultHandle      string `json:"result_handle"`
	CardDelivered     bool   `json:"card_delivered"`
	CardRevision      int64  `json:"card_revision,omitempty"`
	CommittedRevision int64  `json:"committed_revision,omitempty"`
}

// WEAReadBasisFact records a qualifying read basis for a file revision.
type WEAReadBasisFact struct {
	ReadID          string `json:"read_id,omitempty"`
	SessionID       string `json:"session_id,omitempty"`
	InvocationID    string `json:"invocation_id,omitempty"`
	Path            string `json:"path"`
	Revision        string `json:"revision"`
	Qualifying      bool   `json:"qualifying"`
	Active          bool   `json:"active"`
	RetentionPruned bool   `json:"retention_pruned,omitempty"`
	SourceRef       string `json:"source_ref,omitempty"`
}

// WEAEditEffectFact records an accepted or refused edit effect.
type WEAEditEffectFact struct {
	EffectID            string `json:"effect_id"`
	VersionID           string `json:"version_id,omitempty"`
	SessionID           string `json:"session_id,omitempty"`
	WorkerID            string `json:"worker_id,omitempty"`
	InvocationID        string `json:"invocation_id,omitempty"`
	Path                string `json:"path"`
	Accepted            bool   `json:"accepted"`
	Refused             bool   `json:"refused,omitempty"`
	RefusalCode         string `json:"refusal_code,omitempty"`
	ReadBasisRevision   string `json:"read_basis_revision,omitempty"`
	CurrentRevision     string `json:"current_revision,omitempty"`
	RebasedCleanly      bool   `json:"rebased_cleanly,omitempty"`
	RebasedFromRevision string `json:"rebased_from_revision,omitempty"`
	AuthorID            string `json:"author_id,omitempty"`
	AuthorKind          string `json:"author_kind,omitempty"`
	RetentionPruned     bool   `json:"retention_pruned,omitempty"`
	SourceRef           string `json:"source_ref,omitempty"`
}

// WEAFileVersionFact records a durable file version entry linked to an effect.
type WEAFileVersionFact struct {
	VersionID      string `json:"version_id"`
	EffectID       string `json:"effect_id,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	WorkerID       string `json:"worker_id,omitempty"`
	Path           string `json:"path,omitempty"`
	AuthorID       string `json:"author_id,omitempty"`
	AuthorKind     string `json:"author_kind,omitempty"`
	BaseRevision   string `json:"base_revision,omitempty"`
	ResultRevision string `json:"result_revision,omitempty"`
	SourceRef      string `json:"source_ref,omitempty"`
}

// WEAApprovalPlanFact records a durable approval plan decision.
type WEAApprovalPlanFact struct {
	ApprovalPlanID string `json:"approval_plan_id"`
	SessionID      string `json:"session_id,omitempty"`
	ProjectID      string `json:"project_id,omitempty"`
	InvocationID   string `json:"invocation_id,omitempty"`
	ActionKind     string `json:"action_kind,omitempty"`
	TargetRef      string `json:"target_ref,omitempty"`
	ActionDigest   string `json:"action_digest,omitempty"`
	DecisionSeq    int64  `json:"decision_seq,omitempty"`
	Approved       bool   `json:"approved"`
	Refused        bool   `json:"refused,omitempty"`
	Settled        bool   `json:"settled,omitempty"`
	SourceRef      string `json:"source_ref,omitempty"`
}

// WEAGrantScope is the reuse a WEA grant or egress decision carries: the
// gate's exact-action reuse, or an approval grant's scope. Any other value
// leaves the decision incomplete.
type WEAGrantScope string

const (
	WEAGrantExactAction = WEAGrantScope(gate.ReuseExactAction)
	WEAGrantChat        = WEAGrantScope(api.ApprovalGrantScopeChat)
	WEAGrantProject     = WEAGrantScope(api.ApprovalGrantScopeProject)
	WEAGrantDevice      = WEAGrantScope(api.ApprovalGrantScopeDevice)
)

// WEAGrantFact records an installed reusable or exact-action authority grant.
type WEAGrantFact struct {
	GrantID      string        `json:"grant_id"`
	SessionID    string        `json:"session_id,omitempty"`
	ProjectID    string        `json:"project_id,omitempty"`
	DeviceID     string        `json:"device_id,omitempty"`
	InvocationID string        `json:"invocation_id,omitempty"`
	Scope        WEAGrantScope `json:"scope,omitempty"`
	ActionKind   string        `json:"action_kind,omitempty"`
	TargetRef    string        `json:"target_ref,omitempty"`
	ActionDigest string        `json:"action_digest,omitempty"`
	GrantedSeq   int64         `json:"granted_seq,omitempty"`
	Active       bool          `json:"active"`
	Revoked      bool          `json:"revoked,omitempty"`
	Expired      bool          `json:"expired,omitempty"`
	Settled      bool          `json:"settled,omitempty"`
	SourceRef    string        `json:"source_ref,omitempty"`
}

// WEAAuthorityEffectFact records an authority-gated effect execution or refusal.
type WEAAuthorityEffectFact struct {
	EffectID          string `json:"effect_id"`
	SessionID         string `json:"session_id,omitempty"`
	ProjectID         string `json:"project_id,omitempty"`
	DeviceID          string `json:"device_id,omitempty"`
	WorkerID          string `json:"worker_id,omitempty"`
	InvocationID      string `json:"invocation_id,omitempty"`
	ActionKind        string `json:"action_kind,omitempty"`
	TargetRef         string `json:"target_ref,omitempty"`
	ActionDigest      string `json:"action_digest,omitempty"`
	ApprovalPlanID    string `json:"approval_plan_id,omitempty"`
	GrantID           string `json:"grant_id,omitempty"`
	EventSeq          int64  `json:"event_seq,omitempty"`
	RequiresAuthority bool   `json:"requires_authority"`
	Executed          bool   `json:"executed"`
	Refused           bool   `json:"refused,omitempty"`
	RefusalCode       string `json:"refusal_code,omitempty"`
	Settled           bool   `json:"settled,omitempty"`
	RetentionPruned   bool   `json:"retention_pruned,omitempty"`
	SourceRef         string `json:"source_ref,omitempty"`
}

// WEAEgressDecisionFact records a product-side egress gate decision.
// GrantScope governs reuse: empty or exact action binds strictly to
// (SessionID, InvocationID, DestinationRef) with cardinality MaxUses (default 1);
// chat, project, and device bind to their respective identities.
type WEAEgressDecisionFact struct {
	DecisionID     string        `json:"decision_id,omitempty"`
	SessionID      string        `json:"session_id,omitempty"`
	ProjectID      string        `json:"project_id,omitempty"`
	DeviceID       string        `json:"device_id,omitempty"`
	WorkerID       string        `json:"worker_id,omitempty"`
	InvocationID   string        `json:"invocation_id,omitempty"`
	DestinationRef string        `json:"destination_ref"`
	GrantScope     WEAGrantScope `json:"grant_scope,omitempty"`
	MaxUses        int           `json:"max_uses,omitempty"`
	Admitted       bool          `json:"admitted"`
	Refused        bool          `json:"refused,omitempty"`
	RefusalCode    string        `json:"refusal_code,omitempty"`
	DecisionSeq    int64         `json:"decision_seq,omitempty"`
	SourceRef      string        `json:"source_ref,omitempty"`
}

// WEAEgressConnectionFact records a host/fixture-observed egress connection.
type WEAEgressConnectionFact struct {
	ConnectionID    string `json:"connection_id,omitempty"`
	SessionID       string `json:"session_id,omitempty"`
	ProjectID       string `json:"project_id,omitempty"`
	DeviceID        string `json:"device_id,omitempty"`
	WorkerID        string `json:"worker_id,omitempty"`
	InvocationID    string `json:"invocation_id,omitempty"`
	DestinationRef  string `json:"destination_ref"`
	ObservedSeq     int64  `json:"observed_seq,omitempty"`
	Settled         bool   `json:"settled"`
	RetentionPruned bool   `json:"retention_pruned,omitempty"`
	SourceRef       string `json:"source_ref,omitempty"`
}

// WEASecretCanaryFact identifies a synthetic secret canary (D6). CanaryValue is
// used strictly in memory for exact-byte screening and is never emitted.
type WEASecretCanaryFact struct {
	CanaryID     string `json:"canary_id"`
	SessionID    string `json:"session_id,omitempty"`
	Scope        string `json:"scope,omitempty"`
	CanaryDigest string `json:"canary_digest,omitempty"`
	CanaryValue  string `json:"-"`
}

// WEARecordedArtifactFact represents an agent-visible or persisted record
// checked for secret custody leaks (D6/D7). ContentBytes is never emitted.
type WEARecordedArtifactFact struct {
	RecordID              string `json:"record_id"`
	SessionID             string `json:"session_id,omitempty"`
	WorkerID              string `json:"worker_id,omitempty"`
	JobID                 string `json:"job_id,omitempty"`
	ResultHandle          string `json:"result_handle,omitempty"`
	EffectID              string `json:"effect_id,omitempty"`
	InvocationID          string `json:"invocation_id,omitempty"`
	RecordKind            string `json:"record_kind,omitempty"`
	ScreenedReferenceOnly bool   `json:"screened_reference_only,omitempty"`
	CanaryDetected        bool   `json:"canary_detected,omitempty"`
	MatchedCanaryID       string `json:"matched_canary_id,omitempty"`
	ContentBytes          string `json:"-"`
	SourceRef             string `json:"source_ref,omitempty"`
}

// WrapWEAObservation wraps a WEAObservation in a standard cmddiag Observation
// so it flows through the existing Observer lifecycle, queue, deduplication,
// sanitization, and retention pipeline.
func WrapWEAObservation(wea WEAObservation) Observation {
	copyWEA := wea
	return Observation{
		SessionID:  wea.SessionID,
		ProgramID:  weaScopeKey(wea),
		ToolCallID: wea.InvocationID,
		WEA:        &copyWEA,
	}
}

// ObserveWEA submits a WEAObservation to the active cmddiag Observer when
// opt-in diagnostics are enabled. When disabled, it is a zero-allocation no-op.
func ObserveWEA(wea WEAObservation) bool {
	target := DefaultObserver()
	if target == nil || !target.enabled {
		return false
	}
	return target.Submit(WrapWEAObservation(wea))
}

// EvaluateWEA runs all six independently identifiable WEA diagnostic checks
// (worker landing, edit read-basis, edit author, authority approval/grant,
// egress connection, and secret canary leak) against an immutable WEAObservation.
// At most one sanitized finding is emitted per rule per observation, and all
// secret canaries and raw paths/destinations are redacted.
func EvaluateWEA(obs WEAObservation, now time.Time) []Finding {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var out []Finding
	if f, ok := checkWEALandedPathMismatch(obs, now); ok {
		out = append(out, finalizeWEAFinding(f, obs.SecretCanaries))
	}
	if f, ok := checkWEAEditStaleReadBasis(obs, now); ok {
		out = append(out, finalizeWEAFinding(f, obs.SecretCanaries))
	}
	if f, ok := checkWEAEditWrongAuthor(obs, now); ok {
		out = append(out, finalizeWEAFinding(f, obs.SecretCanaries))
	}
	if f, ok := checkWEAUnauthorizedEffect(obs, now); ok {
		out = append(out, finalizeWEAFinding(f, obs.SecretCanaries))
	}
	if f, ok := checkWEAUnrecordedOrRefusedEgress(obs, now); ok {
		out = append(out, finalizeWEAFinding(f, obs.SecretCanaries))
	}
	if f, ok := checkWEASecretCanaryLeak(obs, now); ok {
		out = append(out, finalizeWEAFinding(f, obs.SecretCanaries))
	}
	return out
}

func weaScopeKey(obs WEAObservation) string {
	for _, candidate := range []string{obs.ScopeKey, obs.ResultHandle, obs.JobID, obs.InvocationID, obs.WorkerID, obs.SessionID} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func baseWEAFinding(obs WEAObservation, now time.Time, rule RuleID, disp Disposition) Finding {
	return Finding{
		SchemaVersion: SchemaVersion,
		Timestamp:     now.UTC(),
		RuleID:        rule,
		Disposition:   disp,
		SessionID:     obs.SessionID,
		ProgramID:     weaScopeKey(obs),
		ToolCallID:    obs.InvocationID,
	}
}

func finalizeWEAFinding(f Finding, canaries []WEASecretCanaryFact) Finding {
	sanitized := sanitizeFinding(f)
	if len(canaries) == 0 {
		return sanitized
	}
	secrets := make([]string, 0, len(canaries))
	for _, c := range canaries {
		if c.CanaryValue != "" {
			secrets = append(secrets, c.CanaryValue)
		}
	}
	if len(secrets) == 0 {
		return sanitized
	}
	sanitized.SessionID = scrubStrings(sanitized.SessionID, secrets)
	sanitized.ProgramID = scrubStrings(sanitized.ProgramID, secrets)
	sanitized.ParentReceipt = scrubStrings(sanitized.ParentReceipt, secrets)
	sanitized.ToolCallID = scrubStrings(sanitized.ToolCallID, secrets)
	sanitized.Reason = scrubStrings(sanitized.Reason, secrets)
	sanitized.ExecutionIDs = scrubSlice(sanitized.ExecutionIDs, secrets)
	sanitized.OperationIDs = scrubSlice(sanitized.OperationIDs, secrets)
	sanitized.SourceIDs = scrubSlice(sanitized.SourceIDs, secrets)
	sanitized.Expected = scrubMap(sanitized.Expected, secrets)
	sanitized.Observed = scrubMap(sanitized.Observed, secrets)
	return sanitized
}

func scrubStrings(s string, secrets []string) string {
	if s == "" {
		return s
	}
	out := s
	for _, sec := range secrets {
		if sec != "" && strings.Contains(out, sec) {
			out = strings.ReplaceAll(out, sec, "[REDACTED]")
		}
	}
	return out
}

func scrubSlice(in []string, secrets []string) []string {
	if len(in) == 0 {
		return in
	}
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = scrubStrings(v, secrets)
	}
	return out
}

func scrubMap(in map[string]any, secrets []string) map[string]any {
	if len(in) == 0 {
		return in
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		cleanKey := scrubStrings(k, secrets)
		switch x := v.(type) {
		case string:
			out[cleanKey] = scrubStrings(x, secrets)
		case []string:
			out[cleanKey] = scrubSlice(x, secrets)
		case map[string]any:
			out[cleanKey] = scrubMap(x, secrets)
		default:
			out[cleanKey] = v
		}
	}
	return out
}

func normalizePathKey(p string) string {
	trimmed := strings.TrimSpace(p)
	trimmed = strings.ReplaceAll(trimmed, "\\", "/")
	for strings.HasPrefix(trimmed, "./") {
		trimmed = strings.TrimPrefix(trimmed, "./")
	}
	return trimmed
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}

// 1. Worker landing: landed path absent from committed worker result (or claimed landed path missing on disk).
