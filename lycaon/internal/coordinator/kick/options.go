package kick

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/pkg/api"
)

// HintResolverFunc resolves a raised OAR hint code to its static copy.
// found is false when the code is unregistered and text is the bare code.
type HintResolverFunc func(code string) (text string, found bool)

// StemHintResolver resolves a stem-only queued kick against the session's bound
// catalog. isHint is true when the bound catalog maps stem to an OAR hint.
type StemHintResolver func(ctx context.Context, sessionID, stem string) (text string, isHint bool, found bool)

type renderTargetKind uint8

const (
	renderTargetAuto renderTargetKind = iota
	renderTargetTemplate
	renderTargetHint
)

type kickRenderTarget struct {
	kind        renderTargetKind
	hintCode    string
	resolveHint HintResolverFunc
}

// DeliveryObservation is shared by guidance and other deliveries of the same fact.
type DeliveryObservation interface {
	Observe()
	Observed() bool
}

type KickOption func(*kickMeta)

// PresentationClaim carries the original fenced presentation arbitration owner
// through kick staging and durable transcript admission.
type PresentationClaim struct {
	ArbitrationID   string
	OccurrenceKey   string
	ClaimantKind    string
	ClaimantID      string
	ClaimGeneration int64
}

// PresentationClaimFromReserved converts a fenced presentation reservation into
// the kick-carried claim passed through admission and acknowledgment.
func PresentationClaimFromReserved(r questionledgers.ReservedClaim) *PresentationClaim {
	return &PresentationClaim{
		ArbitrationID:   r.ArbitrationID,
		OccurrenceKey:   r.OccurrenceKey,
		ClaimantKind:    string(r.ClaimantKind),
		ClaimantID:      r.ClaimantID,
		ClaimGeneration: r.ClaimGeneration,
	}
}

type kickMeta struct {
	subject               string
	presentationClaim     PresentationClaim
	completedAt           *time.Time
	workerDigest          string
	evidenceDigest        string
	commandCompletion     string
	commandRefusal        string
	observation           DeliveryObservation
	topologyOutput        string
	promotedPaths         []string
	scanID                string
	scanStatus            string
	scanCategories        string
	scanFindingsCount     int
	workerRoundNotice     *WorkerRoundNoticeFacts
	batchSeq              int
	batchSeqSet           bool
	vars                  map[string]any
	designForkCriterion   string
	fanoutPlanText        string
	maxFanoutLegs         int
	workerDecisionRequest map[string]any
	renderTarget          kickRenderTarget
}

// WithHintTarget binds a queued kick to its selected OAR hint code and lookup.
func WithHintTarget(code string, resolve HintResolverFunc) KickOption {
	code = strings.TrimSpace(code)
	return func(m *kickMeta) {
		if code == "" {
			return
		}
		m.renderTarget = kickRenderTarget{
			kind:        renderTargetHint,
			hintCode:    code,
			resolveHint: resolve,
		}
	}
}

// WithTemplateTarget binds a queued kick explicitly to template rendering so a
// later stem lookup cannot substitute a different pack or workflow version.
func WithTemplateTarget() KickOption {
	return func(m *kickMeta) {
		m.renderTarget = kickRenderTarget{kind: renderTargetTemplate}
	}
}

// WithSubject names the job, leg, scan, or process a kick reports, so kicks
// for different subjects queue and render separately.
func WithSubject(subject string) KickOption {
	return func(m *kickMeta) {
		m.subject = strings.TrimSpace(subject)
	}
}

// WithPresentationClaim attaches the original fenced presentation arbitration
// ownership to a queued kick so admission settles only the matching claim.
func WithPresentationClaim(claim PresentationClaim) KickOption {
	return func(m *kickMeta) {
		m.presentationClaim = claim
	}
}

// WithCommandCompletion passes the terminal command envelope into process-finished guidance.
func WithCommandCompletion(completion string) KickOption {
	return func(m *kickMeta) {
		m.commandCompletion = strings.TrimSpace(completion)
	}
}

// WithDeliveryObservation suppresses guidance after its fact has been delivered.
func WithDeliveryObservation(observation DeliveryObservation) KickOption {
	return func(m *kickMeta) { m.observation = observation }
}

// WithCommandRefusal passes a running job's refusal report into process-refused guidance.
func WithCommandRefusal(report string) KickOption {
	return func(m *kickMeta) {
		m.commandRefusal = strings.TrimSpace(report)
	}
}

// WithLegCompletedAt passes completed_ago into the leg-finished kick template.
func WithLegCompletedAt(t time.Time) KickOption {
	return func(m *kickMeta) {
		if !t.IsZero() {
			utc := t.UTC()
			m.completedAt = &utc
		}
	}
}

// WithEvidenceDigest passes curated synthesis evidence navigation into coordinator kicks.
func WithEvidenceDigest(digest string) KickOption {
	return func(m *kickMeta) {
		m.evidenceDigest = strings.TrimSpace(digest)
	}
}

// WithTopologyOutput passes merged topology output into synthesis kicks.
func WithTopologyOutput(output string) KickOption {
	return func(m *kickMeta) {
		m.topologyOutput = strings.TrimSpace(output)
	}
}

// WithDesignForkCriterion passes the design-fork criterion into debate-select kicks.
func WithDesignForkCriterion(criterion string) KickOption {
	return func(m *kickMeta) {
		m.designForkCriterion = strings.TrimSpace(criterion)
	}
}

// WithFanoutPlanText passes a formatted fanout plan into fanout execute kicks.
func WithFanoutPlanText(text string) KickOption {
	return func(m *kickMeta) {
		m.fanoutPlanText = strings.TrimSpace(text)
	}
}

// WithMaxFanoutLegs passes the leg cap into fanout plan kicks.
func WithMaxFanoutLegs(n int) KickOption {
	return func(m *kickMeta) {
		m.maxFanoutLegs = n
	}
}

// WithWorkerDigest passes host-compiled worker proof into coordinator kicks.
func WithWorkerDigest(digest string) KickOption {
	return func(m *kickMeta) {
		m.workerDigest = strings.TrimSpace(digest)
	}
}

// WithWorkerDecisionRequest passes a structured worker request_decision into coordinator kicks.
func WithWorkerDecisionRequest(req api.WorkerDecisionRequest, worker string) KickOption {
	return func(m *kickMeta) {
		question := strings.TrimSpace(req.Question)
		if question == "" {
			return
		}
		opts := make([]string, 0, len(req.Options))
		for _, o := range req.Options {
			if o = strings.TrimSpace(o); o != "" {
				opts = append(opts, o)
			}
		}
		class := string(req.BlockerClass)
		if strings.TrimSpace(class) == "" {
			class = string(api.WorkerBlockerDecision)
		}
		m.workerDecisionRequest = map[string]any{
			"worker":           strings.TrimSpace(worker),
			"job_id":           strings.TrimSpace(req.WorkerID),
			"child_session_id": strings.TrimSpace(req.ChildSessionID),
			"question":         question,
			"options":          opts,
			"blocker_class":    class,
		}
		if id := strings.TrimSpace(req.ArtifactID); id != "" {
			m.workerDecisionRequest["artifact_id"] = id
		}
		if ids := req.ArtifactIDs; len(ids) > 0 {
			clean := make([]string, 0, len(ids))
			for _, id := range ids {
				if id = strings.TrimSpace(id); id != "" {
					clean = append(clean, id)
				}
			}
			if len(clean) > 0 {
				m.workerDecisionRequest["artifact_ids"] = clean
			}
		}
	}
}

// WithScanFinished passes terminal scan facts into the scan-finished kick template.
func WithScanFinished(scanID, status, categories string, findingsCount int) KickOption {
	return func(m *kickMeta) {
		m.scanID = strings.TrimSpace(scanID)
		m.scanStatus = strings.TrimSpace(status)
		m.scanCategories = strings.TrimSpace(categories)
		m.scanFindingsCount = findingsCount
	}
}

// Round notice kinds.
const (
	// RoundNoticeConsumption reports a round's measured consumption.
	RoundNoticeConsumption = "consumption"
	// RoundNoticeQuiet reports a round with no durable progress for a while.
	RoundNoticeQuiet = "quiet"
)

// Round in-flight states a quiet notice names.
const (
	RoundInFlightQueued    = "queued"
	RoundInFlightModelCall = "model_call"
	RoundInFlightTools     = "tools"
)

// WorkerRoundNoticeFacts are the measurements a round notice carries to the
// coordinator. They inform; nothing in them stops or judges the round.
type WorkerRoundNoticeFacts struct {
	JobID string
	// Worker is the name the coordinator addresses the worker by.
	Worker         string
	AgentType      string
	RoundOrdinal   int64
	WorkflowWorkID string
	Kind           string
	// ModelCalls, Tokens and SpendNanoUSD measure the round so far.
	ModelCalls   int
	Tokens       int
	SpendNanoUSD int64
	SpendPriced  bool
	// QuietFor and InFlight describe a quiet round; Tools and ToolsFor name
	// its in-flight batch and how long it has run.
	QuietFor  time.Duration
	InFlight  string
	ToolCalls int
	ToolsDone int
	Tools     []string
	ToolsFor  time.Duration
	// LatestMessageSeq is the seq of the worker's latest message; zero when
	// it has sent none.
	LatestMessageSeq int64
}

// WithWorkerRoundNotice passes one round notice's measurements into its kick.
func WithWorkerRoundNotice(facts WorkerRoundNoticeFacts) KickOption {
	return func(m *kickMeta) {
		facts.JobID = strings.TrimSpace(facts.JobID)
		m.workerRoundNotice = &facts
	}
}

const nanoUSDPerCent = 10_000_000

// renderData projects round notice facts under the names the template reads.
func (f WorkerRoundNoticeFacts) renderData(data map[string]any) {
	data["worker"] = f.Worker
	data["agent_type"] = f.AgentType
	if f.RoundOrdinal > 0 {
		data["round_ordinal"] = f.RoundOrdinal
	}
	if f.WorkflowWorkID != "" {
		data["workflow_work_id"] = f.WorkflowWorkID
	}
	data["notice_kind"] = f.Kind
	data["model_calls"] = f.ModelCalls
	data["tokens"] = f.Tokens
	data["latest_message_seq"] = f.LatestMessageSeq
	// A priced round that cost nothing has no spend to report; one under a
	// cent would round to a misleading $0.00.
	switch {
	case !f.SpendPriced || f.SpendNanoUSD <= 0:
	case f.SpendNanoUSD < nanoUSDPerCent:
		data["spend_under_cent"] = true
	default:
		data["estimated_spend_usd"] = fmt.Sprintf("%.2f", float64(f.SpendNanoUSD)/1e9)
	}
	if f.Kind == RoundNoticeQuiet {
		data["quiet_minutes"] = int(f.QuietFor / time.Minute)
		data["in_flight"] = f.InFlight
		data["tool_calls"] = f.ToolCalls
		data["tools_done"] = f.ToolsDone
		data["tools"] = f.Tools
		data["tools_minutes"] = int(f.ToolsFor / time.Minute)
	}
}

// WithPromotedPaths lists repo-relative paths integrated during overlay promote.
func WithPromotedPaths(paths []string) KickOption {
	return func(m *kickMeta) {
		for _, p := range paths {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			m.promotedPaths = append(m.promotedPaths, p)
		}
	}
}

// WithBatchSeq records the coordinator batch epoch.
func WithBatchSeq(seq int) KickOption {
	return func(m *kickMeta) {
		m.batchSeq = seq
		m.batchSeqSet = true
	}
}

// WithVars merges declared anchor data.
func WithVars(data map[string]any) KickOption {
	return func(m *kickMeta) {
		if len(data) == 0 {
			return
		}
		if m.vars == nil {
			m.vars = make(map[string]any, len(data))
		}
		for k, v := range data {
			m.vars[k] = v
		}
	}
}

func cloneKickMeta(m kickMeta) kickMeta {
	out := kickMeta{
		subject:           m.subject,
		presentationClaim: m.presentationClaim,
		workerDigest:      m.workerDigest,
		evidenceDigest:    m.evidenceDigest,
		commandCompletion: m.commandCompletion,
		commandRefusal:    m.commandRefusal,
		observation:       m.observation,
		topologyOutput:    m.topologyOutput,
		scanID:            m.scanID,
		scanStatus:        m.scanStatus,
		scanCategories:    m.scanCategories,
		scanFindingsCount: m.scanFindingsCount,
		batchSeq:          m.batchSeq,
		batchSeqSet:       m.batchSeqSet,
		fanoutPlanText:    m.fanoutPlanText,
		maxFanoutLegs:     m.maxFanoutLegs,
		renderTarget:      m.renderTarget,
	}
	if m.completedAt != nil {
		t := m.completedAt.UTC()
		out.completedAt = &t
	}
	if m.workerRoundNotice != nil {
		facts := *m.workerRoundNotice
		out.workerRoundNotice = &facts
	}
	if len(m.workerDecisionRequest) > 0 {
		out.workerDecisionRequest = make(map[string]any, len(m.workerDecisionRequest))
		for k, v := range m.workerDecisionRequest {
			out.workerDecisionRequest[k] = v
		}
	}
	if len(m.promotedPaths) > 0 {
		out.promotedPaths = append([]string(nil), m.promotedPaths...)
	}
	if len(m.vars) > 0 {
		out.vars = make(map[string]any, len(m.vars))
		for k, v := range m.vars {
			out.vars[k] = v
		}
	}
	return out
}
