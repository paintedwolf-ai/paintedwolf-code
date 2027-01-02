package workercompletion

import (
	"cmp"
	"encoding/xml"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/workercompletionxml"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReportSpill records a worker report spilled to host data storage because it
// exceeded the coordinator's per-report context budget.
type ReportSpill struct {
	Path string
	// NotKept is the host's sentence on a report over the budget that no file
	// holds. Such a report is shown whole.
	NotKept    string
	TotalRunes int
	TotalLines int
	MaxChars   int
}

// FormatWorkerReportBody renders the worker-authored portion of a completion
// envelope as literal text and JSON, stating each fact once.
func FormatWorkerReportBody(env WorkerCompletionEnvelope) string {
	status, ok := api.ParseWorkerSummaryStatus(env.State)
	if !ok {
		return ""
	}
	state := string(status)
	summary := strings.TrimSpace(env.Summary)
	if summary == "" && env.PolicyNotice == "" {
		summary = defaultWorkerCompletionSummary(state, env.AgentType)
	}
	taskResult := parentTaskResult(summary, env.Body, !env.Report.Empty())
	reportJSON := ""
	if !env.Report.Empty() {
		reportJSON = marshalEnvelopeJSON(env.Report.ParentReport(summary))
	}
	decisionJSON := marshalEnvelopeJSON(env.DecisionRequest)

	var sections []string
	if summary != "" {
		sections = append(sections, summary)
	}
	if taskResult != "" {
		sections = append(sections, taskResult)
	}
	if reportJSON != "" {
		sections = append(sections, reportJSON)
	}
	if rejectedJSON := marshalRejected(env.Rejected); rejectedJSON != "" {
		sections = append(sections, rejectedJSON)
	}
	if decisionJSON != "" {
		sections = append(sections, decisionJSON)
	}
	if len(sections) == 0 {
		return ""
	}
	return enginepaths.RewriteWorkerBranchPaths(strings.Join(sections, "\n\n"))
}

// BoundWorkerReportBody returns the longest prefix of body within maxChars
// runes, preferring a line boundary so spilled reports remain line-pageable.
func BoundWorkerReportBody(body string, maxChars int) (shown string, shownLines, totalLines, shownRunes, totalRunes int, cut bool) {
	totalRunes = utf8.RuneCountInString(body)
	totalLines = textfile.CountLines(body)
	if maxChars <= 0 || totalRunes <= maxChars {
		return body, totalLines, totalLines, totalRunes, totalRunes, false
	}
	lines := strings.Split(body, "\n")
	var b strings.Builder
	usedRunes := 0
	for i, line := range lines {
		lineRunes := utf8.RuneCountInString(line)
		sepRunes := 0
		if i > 0 {
			sepRunes = 1
		}
		if usedRunes+sepRunes+lineRunes > maxChars {
			if i == 0 {
				// First line alone exceeds maxChars: cut cleanly on a rune boundary.
				prefix := takeRunes(line, maxChars)
				b.WriteString(prefix)
				usedRunes = utf8.RuneCountInString(prefix)
				shownLines = 1
			}
			break
		}
		if i > 0 {
			b.WriteByte('\n')
			usedRunes++
		}
		b.WriteString(line)
		usedRunes += lineRunes
		shownLines = i + 1
	}
	return b.String(), shownLines, totalLines, usedRunes, totalRunes, true
}

func takeRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for idx := range s {
		if count == maxRunes {
			return s[:idx]
		}
		count++
	}
	return s
}

// FormatWorkerModelParts splits a worker completion into provenance-separated
// model parts: host-owned metadata and proof under host origin, and
// worker-authored report text under peer_agent untrusted origin wrapped in a
// per-completion datamark nonce frame.
func FormatWorkerModelParts(env WorkerCompletionEnvelope, spill ReportSpill, retrievedAt time.Time) []api.MessageContentPart {
	status, ok := api.ParseWorkerSummaryStatus(env.State)
	if !ok {
		return nil
	}
	hostDoc := workercompletionxml.Doc{
		Worker:       strings.TrimSpace(env.Worker),
		AgentType:    strings.TrimSpace(env.AgentType),
		State:        string(status),
		MergeStatus:  strings.TrimSpace(env.MergeStatus),
		HintCode:     strings.TrimSpace(env.HintCode),
		NextRound:    env.NextRound,
		NextRefused:  strings.TrimSpace(env.NextRefused),
		PolicyNotice: workercompletionxml.Text(strings.TrimSpace(env.PolicyNotice)),
		ProofJSON:    workercompletionxml.Text(marshalEnvelopeJSON(ParentProofFrom(env.Proof))),
	}
	hostBytes, err := xml.MarshalIndent(hostDoc, "", "  ")
	if err != nil {
		return nil
	}
	hostText := enginepaths.RewriteWorkerBranchPaths(string(hostBytes))

	workerBody := FormatWorkerReportBody(env)
	displayBody := workerBody
	if spill.Path != "" {
		var shownLines, shownRunes int
		if spill.MaxChars > 0 {
			displayBody, shownLines, _, shownRunes, _, _ = BoundWorkerReportBody(workerBody, spill.MaxChars)
		} else {
			shownLines = textfile.CountLines(displayBody)
			shownRunes = utf8.RuneCountInString(displayBody)
		}
		totalLines := cmp.Or(spill.TotalLines, textfile.CountLines(workerBody))
		totalRunes := cmp.Or(spill.TotalRunes, utf8.RuneCountInString(workerBody))
		banner := hostmarker.CompactionBanner(fmt.Sprintf(
			"worker_report — %d of %d lines shown (%d of %d chars); full observation at @output/%s",
			shownLines, totalLines, shownRunes, totalRunes, spill.Path,
		))
		hostText += "\n\n" + banner
	}

	parts := []api.MessageContentPart{{
		Content:   hostText,
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierTrusted,
	}}
	if spill.Path == "" && spill.NotKept != "" {
		parts = append(parts, api.MessageContentPart{
			Content:   spill.NotKept,
			Origin:    api.MessageOriginHost,
			Authority: api.ContentAuthorityNone,
			TrustTier: api.ContentTrustTierTrusted,
			Source:    api.ContentSourceWorkerReportNote,
		})
	}
	if strings.TrimSpace(displayBody) != "" {
		label := cmp.Or(strings.TrimSpace(env.Worker), strings.TrimSpace(env.AgentType), "worker")
		parts = append(parts, api.MessageContentPart{
			Content:   datamark.Frame("worker "+label, displayBody, retrievedAt),
			Origin:    api.MessageOriginPeerAgent,
			Authority: api.ContentAuthorityNone,
			TrustTier: api.ContentTrustTierUntrusted,
			Source:    label,
		})
	}
	return parts
}
