package workercompletion

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/workercompletionxml"
	"github.com/lycaon/lycaon/pkg/api"
)

type WorkerCompletionEnvelope struct {
	// Worker is the name the coordinator addresses the worker by.
	Worker          string
	JobID           string
	ChildSessionID  string
	AgentType       string
	State           string
	MergeStatus     string
	HintCode        string
	NextRound       int
	NextRefused     string
	Summary         string
	Body            string
	Digest          string
	Proof           WorkerCompletionProof
	Report          WorkerCompletionReport
	DecisionRequest *api.WorkerDecisionRequest
}

// FormatWorkerCompletionEnvelope renders the parent <task> block from env.
func FormatWorkerCompletionEnvelope(env WorkerCompletionEnvelope) string {
	status, ok := api.ParseWorkerSummaryStatus(env.State)
	if !ok {
		return ""
	}
	state := string(status)
	summary := strings.TrimSpace(env.Summary)
	if summary == "" {
		summary = defaultWorkerCompletionSummary(state, env.AgentType)
	}
	reportJSON := ""
	if !env.Report.Empty() {
		reportJSON = marshalEnvelopeJSON(env.Report.ParentReport())
	}
	decisionJSON := marshalEnvelopeJSON(env.DecisionRequest)
	doc := workercompletionxml.Doc{
		Worker:              strings.TrimSpace(env.Worker),
		AgentType:           strings.TrimSpace(env.AgentType),
		State:               state,
		MergeStatus:         strings.TrimSpace(env.MergeStatus),
		HintCode:            strings.TrimSpace(env.HintCode),
		NextRound:           env.NextRound,
		NextRefused:         strings.TrimSpace(env.NextRefused),
		Summary:             summary,
		TaskResult:          parentTaskResult(summary, env.Body, !env.Report.Empty()),
		Digest:              parentDigest(env.Digest, reportJSON != "" || decisionJSON != ""),
		ProofJSON:           marshalEnvelopeJSON(ParentProofFrom(env.Proof)),
		ReportJSON:          reportJSON,
		DecisionRequestJSON: decisionJSON,
	}
	out, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return ""
	}
	// Command tails and worker prose can embed the absolute branch root.
	return enginepaths.RewriteWorkerBranchPaths(strings.ReplaceAll(string(out), "&#xA;", "\n"))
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

func parentDigest(digest string, hasStructured bool) string {
	if hasStructured {
		return ""
	}
	return strings.TrimSpace(digest)
}

func marshalEnvelopeJSON(v any) string {
	if v == nil {
		return ""
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return ""
	}
	s := string(raw)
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
		Worker:      strings.TrimSpace(doc.Worker),
		AgentType:   strings.TrimSpace(doc.AgentType),
		State:       parsedEnvelopeState(doc.State),
		MergeStatus: strings.TrimSpace(doc.MergeStatus),
		HintCode:    strings.TrimSpace(doc.HintCode),
		NextRound:   doc.NextRound,
		NextRefused: strings.TrimSpace(doc.NextRefused),
		Summary:     strings.TrimSpace(doc.Summary),
		Body:        strings.TrimSpace(doc.TaskResult),
		Digest:      strings.TrimSpace(doc.Digest),
	}
	if proofJSON := strings.TrimSpace(doc.ProofJSON); proofJSON != "" {
		if proof, ok := parseParentProofJSON(proofJSON); ok {
			env.Proof = proof
		}
	}
	if reportJSON := strings.TrimSpace(doc.ReportJSON); reportJSON != "" {
		if report, ok := ParseWorkerCompletionReport(reportJSON); ok {
			env.Report = report
		}
	}
	if decJSON := strings.TrimSpace(doc.DecisionRequestJSON); decJSON != "" {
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

// CompleteActionableResults selects committed results whose completed,
// decision-free structured envelopes appear after the latest user intent boundary.
func CompleteActionableResults(messages []api.Message) []api.WorkerResultRef {
	since := api.UserIntentBoundary(messages)
	var ids []api.WorkerResultRef
	seen := map[string]struct{}{}
	for i := since; i < len(messages); i++ {
		msg := messages[i]
		if msg.WorkerSummary == nil || msg.WorkerSummary.DecisionRequest != nil || msg.WorkerSummary.Status != api.WorkerSummaryStatusComplete {
			continue
		}
		env, ok := ParseMessageEnvelope(msg)
		if !ok || EffectiveLegStatus(env) != LegStatusComplete {
			continue
		}
		id := strings.TrimSpace(msg.WorkerSummary.ResultHandle)
		if id == "" || strings.TrimSpace(env.JobID) == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, api.WorkerResultRef{JobID: env.JobID, ResultID: id})
	}
	return ids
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

// CurrentWorkerNotices selects host data retained in this decision's request.
func CurrentWorkerNotices(messages []api.Message) []string {
	boundary := api.LastHistoricalKickBoundaryBy(len(messages), func(i int) api.Message { return messages[i] })
	deliveredJobs := make(map[string]struct{})
	for _, msg := range messages {
		if jobID := api.TerminalCompletionRecordJobID(msg); jobID != "" {
			deliveredJobs[jobID] = struct{}{}
		}
	}
	seen := make(map[string]struct{})
	var ids []string
	addID := func(id string) {
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for _, msg := range messages[boundary+1:] {
		if msg.Kind != api.MessageKindHostKick {
			continue
		}
		if msg.ID != "" {
			for _, part := range msg.ContentParts {
				if part.Source == api.ContentSourceWorkerResultData && part.Origin == api.MessageOriginHost && part.Authority.Effective() == api.ContentAuthorityNone && strings.TrimSpace(part.Content) != "" {
					addID(msg.ID)
					break
				}
			}
		}
		if noticeID := strings.TrimSpace(msg.RequestAssembly.NoticeMessageID); noticeID != "" {
			if _, ok := deliveredJobs[strings.TrimSpace(msg.WorkerID)]; ok {
				addID(noticeID)
			}
		}
	}
	return ids
}

// CurrentWorkerSummaries selects persisted worker summary message IDs whose
// decision-free results appear in the request sent to the model.
func CurrentWorkerSummaries(messages []api.Message) []string {
	var ids []string
	seen := make(map[string]struct{})
	for _, msg := range messages {
		if msg.WorkerSummary == nil || msg.WorkerSummary.DecisionRequest != nil {
			continue
		}
		id := strings.TrimSpace(msg.ID)
		if id == "" || strings.TrimSpace(msg.WorkerSummary.ResultHandle) == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids
}
