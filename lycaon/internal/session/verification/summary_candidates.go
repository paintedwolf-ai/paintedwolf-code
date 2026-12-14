package verification

import (
	"context"
	"strconv"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
)

var defaultSummaryMatcher = sync.OnceValues(func() (*secretmatch.Matcher, error) {
	return secretmatch.BuildMatcher(secretmatch.Bundled())
})

func defaultSummaryScreen(s string) string {
	return defaultSummaryScreenWithContext(context.Background(), s)
}

func defaultSummaryScreenWithContext(ctx context.Context, s string) string {
	if s == "" {
		return ""
	}
	out, _ := secretmatch.RedactURLCredentials(s)
	matcher, err := defaultSummaryMatcher()
	if err != nil || matcher == nil {
		return "[REDACTED]"
	}
	out, _ = matcher.ProjectLabeledWhere(ctx, "", out, nil)
	return out
}

type candidateCollector struct {
	in             SummaryInput
	objByID        map[string]progress.Row
	screen         func(string) string
	seenKeys       map[string]bool
	seenToolCalls  map[string]bool
	seenPrograms   map[string]bool
	seenReceiptIDs map[string]bool
	candidates     []summaryCandidate
}

func collectSummaryCandidates(in SummaryInput, objectives []progress.Row, objByID map[string]progress.Row, screen func(string) string) []summaryCandidate {
	c := &candidateCollector{
		in:             in,
		objByID:        objByID,
		screen:         screen,
		seenKeys:       make(map[string]bool),
		seenToolCalls:  make(map[string]bool),
		seenPrograms:   make(map[string]bool),
		seenReceiptIDs: make(map[string]bool),
		candidates:     make([]summaryCandidate, 0, len(in.Settlements)+len(in.RunningBindings)+len(in.Records)),
	}
	c.addSettlements()
	c.addRunningBindings()
	c.addProgressHistory(objectives)
	c.addEvidenceRecords()
	return c.candidates
}

func (c *candidateCollector) applyFreshness(att *api.CompletionReportVerificationAttempt, checkID string) {
	if c.in.Freshness == nil || checkID == "" || att.SourceMatch != string(SourceCurrent) {
		return
	}
	if stale, reason := c.in.Freshness(checkID); stale {
		att.SourceMatch = string(SourceChanged)
		att.StaleReason = reason
	}
}

func (c *candidateCollector) addSettlements() {
	for _, s := range c.in.Settlements {
		key := "settlement:" + s.ProgramID + "|" + s.TerminalOccurrenceID
		if c.seenKeys[key] {
			continue
		}
		c.seenKeys[key] = true
		if s.ToolCallID != "" {
			c.seenToolCalls[s.ToolCallID] = true
		}
		if s.ProgramID != "" {
			c.seenPrograms[s.ProgramID] = true
		}
		if s.ChildReceiptID != "" {
			c.seenReceiptIDs[s.ChildReceiptID] = true
		}
		checkRef := strings.TrimSpace(s.ToolCallID)
		if checkRef == "" {
			checkRef = strings.TrimSpace(s.ProgramID)
		}
		display := runeclamp.ClampBytes(strings.TrimSpace(c.screen(s.DisplayName)), 240)
		if display == "" {
			display = checkRef
		}
		subject := runeclamp.ClampBytes(strings.TrimSpace(c.screen(s.Subject)), 240)
		if subject == "" && s.ObjectiveID != "" {
			if row, ok := c.objByID[s.ObjectiveID]; ok && row.Verification != nil {
				subject = runeclamp.ClampBytes(strings.TrimSpace(c.screen(row.Verification.Objective.Artifact.Identity)), 240)
			}
		}
		prior := (!c.in.IntentBoundary.IsZero() && !s.SettledAt.IsZero() && s.SettledAt.Before(c.in.IntentBoundary)) ||
			(c.in.CurrentTurnID != "" && s.TurnID != "" && s.TurnID != c.in.CurrentTurnID)
		execState := normalizeExecutionState(s.ExecutionState)
		observedVerdict := ""
		if execState == "executed" || execState == "unknown" {
			observedVerdict = normalizeObservedVerdict(s.ObservedVerdict)
		}
		var exitCode *int
		if execState == "executed" && s.ExitCode != nil {
			v := *s.ExitCode
			exitCode = &v
		}
		var assertionSatisfied *bool
		if s.AssertionSatisfied != nil {
			v := *s.AssertionSatisfied
			assertionSatisfied = &v
		}
		disp := normalizeRunDisposition(s.RunDisposition)
		att := api.CompletionReportVerificationAttempt{
			CheckRef:           checkRef,
			ToolCallID:         strings.TrimSpace(s.ToolCallID),
			DisplayName:        display,
			ObjectiveID:        s.ObjectiveID,
			Subject:            subject,
			ObservedVersion:    s.SourceRevision,
			ObjectiveDecision:  normalizeOptionalDecision(s.ObjectiveDecision),
			RunDisposition:     disp,
			ExecutionState:     execState,
			ObservedVerdict:    observedVerdict,
			ExitCode:           exitCode,
			AssertionSatisfied: assertionSatisfied,
			SourceMatch:        string(sourceMatch(s.SourceRevision, s.SourceRootDigest, c.in.CurrentRevision, c.in.CurrentRootDigest)),
			Coverage:           coverageForDisposition(disp),
			PriorUserIntent:    prior,
			DetailRef:          screenedDetailRef(s.DetailRef, c.screen),
			RefusalCode:        strings.TrimSpace(s.RefusalCode),
		}
		c.applyFreshness(&att, checkRef)
		c.candidates = append(c.candidates, summaryCandidate{
			key:        key,
			timestamp:  s.SettledAt,
			attempt:    att,
			hasVersion: s.SourceRevision != "" && s.SourceRootDigest != "",
		})
	}
}

func (c *candidateCollector) addRunningBindings() {
	for _, b := range c.in.RunningBindings {
		if (b.ProgramID != "" && c.seenPrograms[b.ProgramID]) || (b.ToolCallID != "" && c.seenToolCalls[b.ToolCallID]) {
			continue
		}
		key := "running:" + b.ProgramID
		if b.ProgramID == "" {
			key = "running:" + b.ToolCallID
		}
		if c.seenKeys[key] {
			continue
		}
		c.seenKeys[key] = true
		if b.ProgramID != "" {
			c.seenPrograms[b.ProgramID] = true
		}
		if b.ToolCallID != "" {
			c.seenToolCalls[b.ToolCallID] = true
		}
		checkRef := strings.TrimSpace(b.ToolCallID)
		if checkRef == "" {
			checkRef = strings.TrimSpace(b.ProgramID)
		}
		display := runeclamp.ClampBytes(strings.TrimSpace(c.screen(b.DisplayName)), 240)
		if display == "" {
			display = checkRef
		}
		subject := runeclamp.ClampBytes(strings.TrimSpace(c.screen(b.Objective.Artifact.Identity)), 240)
		prior := (!c.in.IntentBoundary.IsZero() && !b.AdmittedAt.IsZero() && b.AdmittedAt.Before(c.in.IntentBoundary)) ||
			(c.in.CurrentTurnID != "" && b.Objective.TurnID != "" && b.Objective.TurnID != c.in.CurrentTurnID)
		disp := normalizeRunDisposition(b.RunDisposition)
		c.candidates = append(c.candidates, summaryCandidate{
			key:       key,
			timestamp: b.AdmittedAt,
			attempt: api.CompletionReportVerificationAttempt{
				CheckRef:        checkRef,
				ToolCallID:      strings.TrimSpace(b.ToolCallID),
				DisplayName:     display,
				ObjectiveID:     b.Objective.ItemID,
				Subject:         subject,
				ObservedVersion: b.Objective.Artifact.Version,
				RunDisposition:  disp,
				ExecutionState:  "running",
				ObservedVerdict: "",
				SourceMatch:     string(sourceMatch(b.Objective.Artifact.Version, b.Objective.Artifact.Identity, c.in.CurrentRevision, c.in.CurrentRootDigest)),
				Coverage:        coverageForDisposition(disp),
				PriorUserIntent: prior,
			},
			hasVersion: b.Objective.Artifact.Version != "",
		})
	}
}

func (c *candidateCollector) addProgressHistory(objectives []progress.Row) {
	for _, row := range objectives {
		v := row.Verification
		for i, h := range v.History {
			rid := strings.TrimSpace(h.Observation.ReceiptID)
			if rid != "" && (c.seenReceiptIDs[rid] || c.seenToolCalls[rid]) {
				continue
			}
			key := "history:" + row.ID + ":" + rid
			if rid == "" {
				key = "history:" + row.ID + ":" + strconv.Itoa(i)
			}
			if c.seenKeys[key] {
				continue
			}
			c.seenKeys[key] = true
			if rid != "" {
				c.seenReceiptIDs[rid] = true
			}
			prior := c.in.CurrentTurnID != "" && v.Objective.TurnID != "" && v.Objective.TurnID != c.in.CurrentTurnID
			execState := "executed"
			observedVerdict := verdictFromDecision(h.Decision.Status)
			if !h.Observation.Executed && h.Observation.RefusalCode != "" {
				execState = "unstarted"
				observedVerdict = ""
			} else if !h.Observation.Executed {
				execState = "unknown"
			}
			satisfied := h.Decision.Status == "verified"
			var assertionPtr *bool
			if execState == "executed" {
				assertionPtr = &satisfied
			}
			subject := runeclamp.ClampBytes(strings.TrimSpace(c.screen(v.Objective.Artifact.Identity)), 240)
			display := runeclamp.ClampBytes(strings.TrimSpace(c.screen(row.Label)), 240)
			if display == "" {
				display = subject
			}
			if display == "" {
				display = row.ID
			}
			checkRef := rid
			if checkRef == "" {
				checkRef = row.ID
			}
			var match string
			if v.Objective.Artifact.Kind == "source_tree" {
				match = string(sourceMatch(v.Objective.Artifact.Version, v.Objective.Artifact.Identity, c.in.CurrentRevision, c.in.CurrentRootDigest))
			} else if h.Decision.Reason != "unavailable_or_stale_subject" {
				match = string(SourceCurrent)
			} else {
				match = string(SourceChanged)
			}
			c.candidates = append(c.candidates, summaryCandidate{
				key:       key,
				timestamp: v.DeclaredAt,
				attempt: api.CompletionReportVerificationAttempt{
					CheckRef:           checkRef,
					DisplayName:        display,
					ObjectiveID:        row.ID,
					Subject:            subject,
					ObservedVersion:    v.Objective.Artifact.Version,
					ObjectiveDecision:  normalizeOptionalDecision(h.Decision.Status),
					RunDisposition:     "exact",
					ExecutionState:     execState,
					ObservedVerdict:    observedVerdict,
					AssertionSatisfied: assertionPtr,
					SourceMatch:        match,
					Coverage:           "declared_objective",
					PriorUserIntent:    prior,
					RefusalCode:        strings.TrimSpace(h.Observation.RefusalCode),
				},
				hasVersion: v.Objective.Artifact.Version != "",
			})
		}
	}
}

func (c *candidateCollector) addEvidenceRecords() {
	for i, record := range c.in.Records {
		producer, _ := record.Artifacts["producer"].(string)
		isCheck, _ := record.Artifacts["is_check"].(bool)
		if record.TypedGateType() != evidence.GateTypeVerify || !isCheck || (producer != ProducerVerify && producer != ProducerCommand) {
			continue
		}
		checkID, _ := record.Artifacts["check_id"].(string)
		programID, _ := record.Artifacts["program_id"].(string)
		if (checkID != "" && (c.seenToolCalls[checkID] || c.seenReceiptIDs[checkID])) || (programID != "" && c.seenPrograms[programID]) {
			continue
		}
		key := "evidence:" + checkID
		if checkID == "" {
			key = "evidence:idx:" + strconv.Itoa(i)
		}
		if c.seenKeys[key] {
			continue
		}
		c.seenKeys[key] = true
		if checkID != "" {
			c.seenToolCalls[checkID] = true
		}
		if programID != "" {
			c.seenPrograms[programID] = true
		}
		cmd, _ := record.Artifacts["command"].(string)
		cwd, _ := record.Artifacts["cwd"].(string)
		rev, _ := record.Artifacts["source_revision"].(string)
		rootDigest, _ := record.Artifacts["source_root_digest"].(string)
		intentID, _ := record.Artifacts["user_intent_id"].(string)
		disp := "observation"
		if strings.TrimSpace(c.in.ConfiguredVerifyCommand) != "" &&
			commandsurface.SameCommandLine(cmd, c.in.ConfiguredVerifyCommand) &&
			(strings.TrimSpace(cwd) == "" || strings.TrimSpace(cwd) == ".") {
			disp = "configured_project_check"
		}
		prior := (!c.in.IntentBoundary.IsZero() && record.GateAt().Before(c.in.IntentBoundary)) ||
			(c.in.CurrentTurnID != "" && intentID != "" && intentID != c.in.CurrentTurnID)
		checkRef := strings.TrimSpace(checkID)
		if checkRef == "" {
			checkRef = strings.TrimSpace(programID)
		}
		if checkRef == "" {
			checkRef = "check-" + strconv.Itoa(i+1)
		}
		display := runeclamp.ClampBytes(strings.TrimSpace(c.screen(cmd)), 240)
		if display == "" {
			display = checkRef
		}
		var exitCode *int
		switch v := record.Artifacts["exit_code"].(type) {
		case int:
			exitCode = &v
		case float64:
			n := int(v)
			exitCode = &n
		case int64:
			n := int(v)
			exitCode = &n
		}
		att := api.CompletionReportVerificationAttempt{
			CheckRef:        checkRef,
			ToolCallID:      strings.TrimSpace(checkID),
			DisplayName:     display,
			ObservedVersion: rev,
			RunDisposition:  disp,
			ExecutionState:  "executed",
			ObservedVerdict: normalizeObservedVerdict(record.GateVerdict),
			ExitCode:        exitCode,
			SourceMatch:     string(sourceMatch(rev, rootDigest, c.in.CurrentRevision, c.in.CurrentRootDigest)),
			Coverage:        coverageForDisposition(disp),
			PriorUserIntent: prior,
		}
		c.applyFreshness(&att, checkID)
		c.candidates = append(c.candidates, summaryCandidate{
			key:        key,
			timestamp:  record.GateAt(),
			attempt:    att,
			hasVersion: rev != "" && rootDigest != "",
		})
	}
}

func effectiveObjectivePriority(v *progress.VerificationRecord, currentRev, currentRoot string) int {
	if v == nil {
		return 1
	}
	status := v.Decision.Status
	if status == "verified" && v.Objective.Artifact.Kind == "source_tree" {
		if sourceMatch(v.Objective.Artifact.Version, v.Objective.Artifact.Identity, currentRev, currentRoot) != SourceCurrent {
			return objectivePriority("unverified")
		}
	}
	return objectivePriority(status)
}

func objectivePriority(status string) int {
	switch status {
	case "failed":
		return 0
	case "unverified":
		return 1
	case "verified":
		return 2
	case "skipped":
		return 3
	default:
		return 1
	}
}

func normalizeDecision(status string) string {
	switch status {
	case "verified", "failed", "unverified", "skipped":
		return status
	default:
		return "unverified"
	}
}

func normalizeOptionalDecision(status string) string {
	switch status {
	case "verified", "failed", "unverified", "skipped":
		return status
	default:
		return ""
	}
}

func normalizeExecutionState(state string) string {
	switch state {
	case "unstarted", "running", "executed", "unknown":
		return state
	default:
		return "unknown"
	}
}

func normalizeObservedVerdict(verdict string) string {
	switch verdict {
	case "passed", "failed", "unverifiable", "skipped":
		return verdict
	default:
		return ""
	}
}

func normalizeRunDisposition(disp string) string {
	switch disp {
	case "exact", "related", "configured_project_check", "observation":
		return disp
	default:
		return "observation"
	}
}

func coverageForDisposition(disp string) string {
	switch disp {
	case "exact":
		return "declared_objective"
	case "related":
		return "related_attempt"
	case "configured_project_check":
		return "project_check"
	default:
		return "undeclared"
	}
}

func verdictFromDecision(status string) string {
	switch status {
	case "verified":
		return "passed"
	case "failed":
		return "failed"
	case "skipped":
		return "skipped"
	default:
		return "unverifiable"
	}
}

func screenedDetailRef(ref string, screen func(string) string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if strings.ContainsAny(ref, " \t\r\n") {
		return ""
	}
	if !strings.HasPrefix(ref, "output:") && !strings.HasPrefix(ref, "tool-output/") && !strings.HasPrefix(ref, "artifact:") && !strings.HasPrefix(ref, "receipt:") {
		return ""
	}
	return runeclamp.ClampBytes(strings.TrimSpace(screen(ref)), 240)
}
