package verification

import (
	"cmp"
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
)

var defaultSummaryMatcher = sync.OnceValues(secretmatch.BuildMatcher)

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

// refuse drops a candidate whose host-written value is outside its vocabulary.
func refuseCandidate(key string, field string, value any) {
	slog.Warn("verification summary refused a value outside its vocabulary", "candidate", key, "field", field, "value", value)
}

func (c *candidateCollector) sourceMatch(recordedRevision, recordedRoot string) api.VerificationSourceMatch {
	if c.in.SourceUnread {
		return ""
	}
	return sourceMatch(recordedRevision, recordedRoot, c.in.CurrentRevision, c.in.CurrentRootDigest)
}

func (c *candidateCollector) applyFreshness(att *api.CompletionReportVerificationAttempt, checkID string) {
	if c.in.Freshness == nil || checkID == "" {
		return
	}
	if att.SourceMatch != api.VerificationSourceMatchCurrent && (!c.in.SourceUnread || att.SourceMatch != "") {
		return
	}
	if stale, reason := c.in.Freshness(checkID); stale {
		att.SourceMatch = api.VerificationSourceMatchDifferentSource
		att.StaleReason = reason
	}
}

func (c *candidateCollector) inspectableToolCallID(rawToolCallID, ownerSessionID string) string {
	id := strings.TrimSpace(rawToolCallID)
	if id == "" {
		return ""
	}
	reportSession := strings.TrimSpace(c.in.SessionID)
	if reportSession == "" {
		return id
	}
	if strings.TrimSpace(ownerSessionID) != reportSession {
		return ""
	}
	return id
}

// replaced reports whether the item was removed or now has another check than
// the one a run was started for.
func (c *candidateCollector) replaced(item string, checkID uint64) bool {
	if item == "" {
		return false
	}
	row, ok := c.objByID[item]
	return !ok || row.Verification.CheckID != checkID
}

// relatedToReplacement is how a run of a replaced check stands to the item's
// check: it certifies nothing there.
func relatedToReplacement(was api.VerificationRunDisposition) api.VerificationRunDisposition {
	if was == api.VerificationRunDispositionExact {
		return api.VerificationRunDispositionRelated
	}
	return was
}

func (c *candidateCollector) addSettlements() {
	for _, s := range c.in.Settlements {
		key := "settlement:" + s.ProgramID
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
		display := runeclamp.FitBytes(strings.TrimSpace(c.screen(s.DisplayName)), 240)
		if display == "" {
			display = checkRef
		}
		subject := runeclamp.FitBytes(strings.TrimSpace(c.screen(s.Subject)), 240)
		replaced := c.replaced(s.ObjectiveID, s.CheckID)
		if subject == "" && !replaced {
			if row, ok := c.objByID[s.ObjectiveID]; ok {
				subject = runeclamp.FitBytes(strings.TrimSpace(c.screen(row.Verification.Objective.Artifact.Identity)), 240)
			}
		}
		prior := (!c.in.IntentBoundary.IsZero() && !s.SettledAt.IsZero() && s.SettledAt.Before(c.in.IntentBoundary)) ||
			(c.in.CurrentTurnID != "" && s.TurnID != "" && s.TurnID != c.in.CurrentTurnID)
		if field, value, ok := settlementVocabulary(s); !ok {
			refuseCandidate(key, field, value)
			continue
		}
		execState := s.ExecutionState
		var observedVerdict api.VerificationObservedVerdict
		if execState == api.VerificationExecutionStateExecuted || execState == api.VerificationExecutionStateUnknown {
			observedVerdict = s.ObservedVerdict
		}
		var exitCode *int
		if execState == api.VerificationExecutionStateExecuted && s.ExitCode != nil {
			v := *s.ExitCode
			exitCode = &v
		}
		var assertionSatisfied *bool
		if s.AssertionSatisfied != nil && !replaced {
			v := *s.AssertionSatisfied
			assertionSatisfied = &v
		}
		disp, decision := s.RunDisposition, s.ObjectiveDecision
		if replaced {
			disp, decision = relatedToReplacement(disp), ""
		}
		att := api.CompletionReportVerificationAttempt{
			CheckRef:           checkRef,
			ToolCallID:         c.inspectableToolCallID(s.ToolCallID, s.SessionID),
			DisplayName:        display,
			ObjectiveID:        s.ObjectiveID,
			Subject:            subject,
			ObservedVersion:    s.SourceRevision,
			ObjectiveDecision:  decision,
			RunDisposition:     disp,
			ExecutionState:     execState,
			ObservedVerdict:    observedVerdict,
			ExitCode:           exitCode,
			AssertionSatisfied: assertionSatisfied,
			SourceMatch:        c.sourceMatch(s.SourceRevision, s.SourceRootDigest),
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
		display := runeclamp.FitBytes(strings.TrimSpace(c.screen(b.DisplayName)), 240)
		if display == "" {
			display = checkRef
		}
		subject := runeclamp.FitBytes(strings.TrimSpace(c.screen(b.Objective.Artifact.Identity)), 240)
		prior := (!c.in.IntentBoundary.IsZero() && !b.AdmittedAt.IsZero() && b.AdmittedAt.Before(c.in.IntentBoundary)) ||
			(c.in.CurrentTurnID != "" && b.Objective.TurnID != "" && b.Objective.TurnID != c.in.CurrentTurnID)
		if !knownRunDisposition(b.RunDisposition) {
			refuseCandidate(key, "run_disposition", b.RunDisposition)
			continue
		}
		disp := b.RunDisposition
		if c.replaced(b.Objective.ItemID, b.CheckID) {
			disp = relatedToReplacement(disp)
		}
		var match api.VerificationSourceMatch
		if !c.in.SourceUnread {
			match = api.VerificationSourceMatchUnknown
			if a := b.Objective.Artifact; a.Kind == progress.VerificationArtifactSourceTree {
				match = c.sourceMatch(a.Version, a.Identity)
			}
		}
		c.candidates = append(c.candidates, summaryCandidate{
			key:       key,
			timestamp: b.AdmittedAt,
			attempt: api.CompletionReportVerificationAttempt{
				CheckRef:        checkRef,
				ToolCallID:      c.inspectableToolCallID(b.ToolCallID, b.Objective.SessionID),
				DisplayName:     display,
				ObjectiveID:     b.Objective.ItemID,
				Subject:         subject,
				ObservedVersion: b.Objective.Artifact.Version,
				RunDisposition:  disp,
				ExecutionState:  api.VerificationExecutionStateRunning,
				SourceMatch:     match,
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
			if !knownDecision(h.Decision.Status) {
				refuseCandidate(key, "objective_decision", h.Decision.Status)
				continue
			}
			prior := c.in.CurrentTurnID != "" && v.Objective.TurnID != "" && v.Objective.TurnID != c.in.CurrentTurnID
			execState := api.VerificationExecutionStateExecuted
			observedVerdict := verdictFromDecision(h.Decision.Status)
			if !h.Observation.Executed && h.Observation.RefusalCode != "" {
				execState = api.VerificationExecutionStateUnstarted
				observedVerdict = ""
			} else if !h.Observation.Executed {
				execState = api.VerificationExecutionStateUnknown
			}
			satisfied := h.Decision.Status == api.VerificationDecisionVerified
			var assertionPtr *bool
			if execState == api.VerificationExecutionStateExecuted {
				assertionPtr = &satisfied
			}
			subject := runeclamp.FitBytes(strings.TrimSpace(c.screen(v.Objective.Artifact.Identity)), 240)
			display := runeclamp.FitBytes(strings.TrimSpace(c.screen(row.Label)), 240)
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
			var match api.VerificationSourceMatch
			if v.Objective.Artifact.Kind == progress.VerificationArtifactSourceTree {
				match = c.sourceMatch(v.Objective.Artifact.Version, v.Objective.Artifact.Identity)
			} else if h.Decision.Reason != "unavailable_or_stale_subject" {
				match = api.VerificationSourceMatchCurrent
			} else {
				match = api.VerificationSourceMatchDifferentSource
			}
			c.candidates = append(c.candidates, summaryCandidate{
				key:       key,
				timestamp: cmp.Or(h.RecordedAt, v.DeclaredAt),
				attempt: api.CompletionReportVerificationAttempt{
					CheckRef:           checkRef,
					DisplayName:        display,
					ObjectiveID:        row.ID,
					Subject:            subject,
					ObservedVersion:    v.Objective.Artifact.Version,
					ObjectiveDecision:  h.Decision.Status,
					RunDisposition:     api.VerificationRunDispositionExact,
					ExecutionState:     execState,
					ObservedVerdict:    observedVerdict,
					AssertionSatisfied: assertionPtr,
					SourceMatch:        match,
					Coverage:           coverageForDisposition(api.VerificationRunDispositionExact),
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
		verdict := api.VerificationObservedVerdict(record.GateVerdict)
		if verdict != "" && !knownObservedVerdict(verdict) {
			refuseCandidate(key, "observed_verdict", record.GateVerdict)
			continue
		}
		disp := api.VerificationRunDispositionObservation
		if strings.TrimSpace(c.in.ConfiguredVerifyCommand) != "" &&
			commandsurface.SameCommandLine(cmd, c.in.ConfiguredVerifyCommand) &&
			(strings.TrimSpace(cwd) == "" || strings.TrimSpace(cwd) == ".") {
			disp = api.VerificationRunDispositionConfiguredProjectCheck
		}
		prior := isPriorTurnVerifyRecord(record, c.in.IntentBoundary, c.in.CurrentTurnID)
		checkRef := strings.TrimSpace(checkID)
		if checkRef == "" {
			checkRef = strings.TrimSpace(programID)
		}
		if checkRef == "" {
			checkRef = "check-" + strconv.Itoa(i+1)
		}
		display := runeclamp.FitBytes(strings.TrimSpace(c.screen(cmd)), 240)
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
		recordSessionID, _ := record.Artifacts["session_id"].(string)
		att := api.CompletionReportVerificationAttempt{
			CheckRef:        checkRef,
			ToolCallID:      c.inspectableToolCallID(checkID, recordSessionID),
			DisplayName:     display,
			ObservedVersion: rev,
			RunDisposition:  disp,
			ExecutionState:  api.VerificationExecutionStateExecuted,
			ObservedVerdict: verdict,
			ExitCode:        exitCode,
			SourceMatch:     c.sourceMatch(rev, rootDigest),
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
	if status == api.VerificationDecisionVerified && v.Objective.Artifact.Kind == progress.VerificationArtifactSourceTree {
		if sourceMatch(v.Objective.Artifact.Version, v.Objective.Artifact.Identity, currentRev, currentRoot) != api.VerificationSourceMatchCurrent {
			return objectivePriority(api.VerificationDecisionUnverified)
		}
	}
	return objectivePriority(status)
}

// settlementVocabulary reports the first settlement field outside its vocabulary.
func settlementVocabulary(s invocation.VerificationSettlement) (string, any, bool) {
	switch {
	case !knownRunDisposition(s.RunDisposition):
		return "run_disposition", s.RunDisposition, false
	case !knownExecutionState(s.ExecutionState):
		return "execution_state", s.ExecutionState, false
	case s.ObservedVerdict != "" && !knownObservedVerdict(s.ObservedVerdict):
		return "observed_verdict", s.ObservedVerdict, false
	case s.ObjectiveDecision != "" && !knownDecision(s.ObjectiveDecision):
		return "objective_decision", s.ObjectiveDecision, false
	}
	return "", nil, true
}

func screenedDetailRef(ref string, screen func(string) string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if !invocation.IsOutputReference(ref) {
		return ""
	}
	return runeclamp.FitBytes(strings.TrimSpace(screen(ref)), 240)
}
