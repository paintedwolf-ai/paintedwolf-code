package workercompletion

import (
	"bytes"
	"cmp"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/workercompletionxml"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

type WorkerCompletionEnvelope struct {
	// Worker is the name the coordinator addresses the worker by.
	Worker         string
	JobID          string
	ChildSessionID string
	AgentType      string
	State          string
	MergeStatus    string
	HintCode       string
	NextRound      int
	NextRefused    string
	// PolicyNotice is what host checks say about the report, never the worker's text.
	PolicyNotice string
	Summary      string
	Body         string
	// Rejected are the references a check did not accept, in the worker's text.
	Rejected        *RejectedReferences
	Proof           WorkerCompletionProof
	Report          WorkerCompletionReport
	DecisionRequest *api.WorkerDecisionRequest
}

// RejectedReferences samples the references of a report that a check did not accept.
type RejectedReferences struct {
	Sample  string `json:"references_not_accepted"`
	Omitted int    `json:"more_not_accepted,omitempty"`
}

// FormatWorkerCompletionEnvelope renders the parent <task> block from env.
func FormatWorkerCompletionEnvelope(env WorkerCompletionEnvelope) string {
	status, ok := api.ParseWorkerSummaryStatus(env.State)
	if !ok {
		return ""
	}
	state := string(status)
	summary := strings.TrimSpace(env.Summary)
	if summary == "" && env.PolicyNotice == "" {
		summary = defaultWorkerCompletionSummary(state, env.AgentType)
	}
	reportJSON := ""
	if !env.Report.Empty() {
		reportJSON = marshalEnvelopeJSON(env.Report.ParentReport(summary))
	}
	doc := workercompletionxml.Doc{
		Worker:              strings.TrimSpace(env.Worker),
		AgentType:           strings.TrimSpace(env.AgentType),
		State:               state,
		MergeStatus:         strings.TrimSpace(env.MergeStatus),
		HintCode:            strings.TrimSpace(env.HintCode),
		NextRound:           env.NextRound,
		NextRefused:         strings.TrimSpace(env.NextRefused),
		PolicyNotice:        workercompletionxml.Text(strings.TrimSpace(env.PolicyNotice)),
		Summary:             workercompletionxml.Text(summary),
		TaskResult:          workercompletionxml.Text(parentTaskResult(summary, env.Body, !env.Report.Empty())),
		ProofJSON:           workercompletionxml.Text(marshalEnvelopeJSON(ParentProofFrom(env.Proof))),
		ReportJSON:          workercompletionxml.Text(reportJSON),
		RejectedJSON:        workercompletionxml.Text(marshalRejected(env.Rejected)),
		DecisionRequestJSON: workercompletionxml.Text(marshalEnvelopeJSON(env.DecisionRequest)),
	}
	out, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return ""
	}
	// Command tails and worker prose can embed the absolute branch root.
	return enginepaths.RewriteWorkerBranchPaths(string(out))
}

func marshalRejected(rejected *RejectedReferences) string {
	if rejected == nil {
		return ""
	}
	return marshalEnvelopeJSON(rejected)
}

func parentTaskResult(summary, body string, hasReport bool) string {
	if hasReport {
		return ""
	}
	body = strings.TrimSpace(body)
	if body == "" || body == summary {
		return ""
	}
	return body
}

func marshalEnvelopeJSON(v any) string {
	if v == nil {
		return ""
	}
	raw, err := literaljson.MarshalIndent(v, "", "  ")
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "{}" || s == "null" {
		return ""
	}
	return s
}

// ParseWorkerCompletionEnvelope reads a parent <task> block. The block carries
// no job or child session; callers take them from the worker summary.
func ParseWorkerCompletionEnvelope(content string) (WorkerCompletionEnvelope, bool) {
	doc, ok := workercompletionxml.Unmarshal(content)
	if !ok {
		return WorkerCompletionEnvelope{}, false
	}
	env := WorkerCompletionEnvelope{
		Worker:       strings.TrimSpace(doc.Worker),
		AgentType:    strings.TrimSpace(doc.AgentType),
		State:        parsedEnvelopeState(doc.State),
		MergeStatus:  strings.TrimSpace(doc.MergeStatus),
		HintCode:     strings.TrimSpace(doc.HintCode),
		NextRound:    doc.NextRound,
		NextRefused:  strings.TrimSpace(doc.NextRefused),
		PolicyNotice: strings.TrimSpace(string(doc.PolicyNotice)),
		Summary:      strings.TrimSpace(string(doc.Summary)),
		Body:         strings.TrimSpace(string(doc.TaskResult)),
	}
	if proofJSON := strings.TrimSpace(string(doc.ProofJSON)); proofJSON != "" {
		if proof, ok := parseParentProofJSON(proofJSON); ok {
			env.Proof = proof
		}
	}
	if reportJSON := strings.TrimSpace(string(doc.ReportJSON)); reportJSON != "" {
		var report WorkerCompletionReport
		if err := json.Unmarshal([]byte(reportJSON), &report); err == nil {
			report.LegStatus = NormalizeReportLegStatus(report.LegStatus)
			if report.LegStatus != "" {
				// The block leaves out a brief that its summary shows.
				report.Brief = cmp.Or(report.Brief, env.Summary)
				env.Report = report
			}
		}
	}
	if rejectedJSON := strings.TrimSpace(string(doc.RejectedJSON)); rejectedJSON != "" {
		var rejected RejectedReferences
		if err := json.Unmarshal([]byte(rejectedJSON), &rejected); err == nil && rejected.Sample != "" {
			env.Rejected = &rejected
		}
	}
	if decJSON := strings.TrimSpace(string(doc.DecisionRequestJSON)); decJSON != "" {
		var dec api.WorkerDecisionRequest
		if err := json.Unmarshal([]byte(decJSON), &dec); err == nil && strings.TrimSpace(dec.Question) != "" {
			env.DecisionRequest = &dec
		}
	}
	if env.State == "" && env.AgentType == "" {
		return WorkerCompletionEnvelope{}, false
	}
	return env, true
}

// parseParentProofJSON decodes a parent proof_json payload in a single pass
// while preserving explicit modern summaries (including empty ones) over legacy
// changed_paths. Legacy changed_paths is only decoded when changed is absent or
// JSON null, so malformed legacy data cannot discard an otherwise valid modern
// proof.
func parseParentProofJSON(proofJSON string) (WorkerCompletionProof, bool) {
	var parsed struct {
		ParentProof
		LegacyChangedPaths json.RawMessage `json:"changed_paths"`
	}
	if err := json.Unmarshal([]byte(proofJSON), &parsed); err != nil {
		return WorkerCompletionProof{}, false
	}
	proof := parsed.Proof()
	if parsed.Changed != nil {
		return proof, true
	}
	rawPaths := bytes.TrimSpace(parsed.LegacyChangedPaths)
	if len(rawPaths) == 0 || bytes.Equal(rawPaths, []byte("null")) {
		return proof, true
	}
	var legacyPaths []string
	if err := json.Unmarshal(rawPaths, &legacyPaths); err != nil || len(legacyPaths) == 0 {
		return proof, true
	}
	proof.ChangedPaths = legacyPaths
	return proof, true
}

// ParseMessageEnvelope parses the structured worker completion envelope carried
// on a transcript message and stamps its job and child-session identities.
func ParseMessageEnvelope(msg api.Message) (WorkerCompletionEnvelope, bool) {
	if msg.WorkerSummary == nil {
		return WorkerCompletionEnvelope{}, false
	}
	env, ok := ParseWorkerCompletionEnvelope(msg.WorkerSummary.Envelope)
	if ok {
		env.JobID, env.ChildSessionID = msg.WorkerSummary.WorkerID, msg.WorkerSummary.ChildSessionID
	}
	return env, ok
}

// EffectiveLegStatus returns the normalized leg status, falling back to envelope state.
func EffectiveLegStatus(env WorkerCompletionEnvelope) string {
	if leg := strings.ToLower(strings.TrimSpace(env.Report.LegStatus)); leg != "" {
		return leg
	}
	return strings.ToLower(strings.TrimSpace(env.State))
}

func defaultWorkerCompletionSummary(state, agentType string) string {
	agent := strings.TrimSpace(agentType)
	if agent == "" {
		agent = "worker"
	}
	switch state {
	case string(api.WorkerSummaryStatusComplete):
		return fmt.Sprintf("%s finished", agent)
	case string(api.WorkerSummaryStatusPartial):
		return fmt.Sprintf("%s finished with remaining work", agent)
	case string(api.WorkerSummaryStatusOpen):
		return fmt.Sprintf("%s finished — changes open on branch", agent)
	case string(api.WorkerSummaryStatusNeedsDecision):
		return fmt.Sprintf("%s needs a decision to continue", agent)
	case string(api.WorkerSummaryStatusHeld):
		return fmt.Sprintf("%s is held", agent)
	case string(api.WorkerSummaryStatusCanceled):
		return fmt.Sprintf("%s canceled", agent)
	case string(api.WorkerSummaryStatusFailed):
		return fmt.Sprintf("%s failed", agent)
	default:
		return ""
	}
}

// parsedEnvelopeState reads the state attribute of a host-written envelope;
// a value outside the settlement vocabulary reads as no state.
func parsedEnvelopeState(raw string) string {
	status, _ := api.ParseWorkerSummaryStatus(strings.TrimSpace(raw))
	return string(status)
}
