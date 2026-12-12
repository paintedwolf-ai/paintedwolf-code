package verification

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/secretmatch"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/pkg/api"
)

var defaultSummaryMatcher = sync.OnceValues(func() (*secretmatch.Matcher, error) {
	return secretmatch.BuildMatcher(secretmatch.Bundled())
})

func defaultSummaryScreen(s string) string {
	if s == "" {
		return ""
	}
	out, _ := secretmatch.RedactURLCredentials(s)
	matcher, err := defaultSummaryMatcher()
	if err != nil || matcher == nil {
		return "[REDACTED]"
	}
	out, _ = matcher.ProjectLabeledWhere(context.Background(), "", out, nil)
	return out
}

// MaxSummaryAttempts is the hard display cap on CompletionReportVerificationSummary.Attempts.
const MaxSummaryAttempts = 6

// SettlementReader reads durable verification settlements for a root session.
type SettlementReader interface {
	ListVerificationSettlements(ctx context.Context, rootSessionID string) ([]invocation.VerificationSettlement, error)
}

// PendingBindingReader reads still-running bound programs before terminal settlement.
type PendingBindingReader interface {
	ListPendingProgramObjectives(ctx context.Context, rootSessionID string) ([]invocation.ProgramObjectiveBinding, error)
}

// SummaryInput holds host-owned inputs for BuildVerificationSummary.
// Model-authored prose, checklist labels/states, and inline markers are never inputs.
type SummaryInput struct {
	Objectives              []progress.Row
	Settlements             []invocation.VerificationSettlement
	RunningBindings         []invocation.ProgramObjectiveBinding
	Records                 []evidence.Record
	ConfiguredVerifyCommand string
	CurrentRevision         string
	CurrentRootDigest       string
	IntentBoundary          time.Time
	CurrentTurnID           string
	Screen                  func(string) string
	Freshness               func(checkID string) (stale bool, reason string)
}

type summaryCandidate struct {
	key        string
	timestamp  time.Time
	seq        int
	attempt    api.CompletionReportVerificationAttempt
	hasVersion bool
}

// BuildVerificationSummary builds the bounded host-authored verification summary.
// Pass 1 selects the last executed exact check per objective (priority:
// failed > unverified > verified > skipped) before recency truncation.
// Pass 2 selects the latest subsequent distinct attempt per objective.
// Pass 3 fills remaining slots up to MaxSummaryAttempts with remaining
// related checks, configured project checks, running checks, and unbound
// observations newest first.
func BuildVerificationSummary(in SummaryInput) *api.CompletionReportVerificationSummary {
	screen := in.Screen
	if screen == nil {
		screen = defaultSummaryScreen
	}

	// 1. Collect and prioritize declared verification objectives.
	// Guard headline selection: current-intent objectives sort ahead of
	// prior-intent objectives, and stale/unknown verified source_tree decisions
	// cannot outrank or masquerade as current verified.
	objectives := make([]progress.Row, 0, len(in.Objectives))
	objByID := make(map[string]progress.Row, len(in.Objectives))
	for _, row := range in.Objectives {
		if row.Verification == nil {
			continue
		}
		objectives = append(objectives, row)
		objByID[row.ID] = row
	}
	slices.SortStableFunc(objectives, func(a, b progress.Row) int {
		aPrior := in.CurrentTurnID != "" && a.Verification.Objective.TurnID != "" && a.Verification.Objective.TurnID != in.CurrentTurnID
		bPrior := in.CurrentTurnID != "" && b.Verification.Objective.TurnID != "" && b.Verification.Objective.TurnID != in.CurrentTurnID
		if aPrior != bPrior {
			if aPrior {
				return 1
			}
			return -1
		}
		pa := effectiveObjectivePriority(a.Verification, in.CurrentRevision, in.CurrentRootDigest)
		pb := effectiveObjectivePriority(b.Verification, in.CurrentRevision, in.CurrentRootDigest)
		if pa != pb {
			return pa - pb
		}
		return 0
	})

	var requested *api.CompletionReportRequestedCheck
	if len(objectives) > 0 {
		v := objectives[0].Verification
		requested = &api.CompletionReportRequestedCheck{
			ObjectiveID: v.Objective.ItemID,
			Subject:     runeclamp.ClampBytes(strings.TrimSpace(screen(v.Objective.Artifact.Identity)), 240),
			Version:     v.Objective.Artifact.Version,
			Assertion:   v.Objective.Predicate.Kind,
			Selector:    runeclamp.ClampBytes(strings.TrimSpace(screen(v.Objective.Predicate.Selector)), 240),
			Expected:    runeclamp.ClampBytes(strings.TrimSpace(screen(v.Objective.Predicate.Expected)), 240),
			Decision:    normalizeDecision(v.Decision.Status),
			Reason:      v.Decision.Reason,
		}
	}

	// 2. Normalize and deduplicate all host-owned candidate attempts across
	// settlements, running bindings, progress history, and evidence records.
	candidates := make([]summaryCandidate, 0, len(in.Settlements)+len(in.RunningBindings)+len(in.Records))
	seenKeys := make(map[string]bool)
	seenToolCalls := make(map[string]bool)
	seenPrograms := make(map[string]bool)
	seenReceiptIDs := make(map[string]bool)

	applyFreshness := func(att *api.CompletionReportVerificationAttempt, checkID string) {
		if in.Freshness == nil || checkID == "" || att.SourceMatch != string(SourceCurrent) {
			return
		}
		if stale, reason := in.Freshness(checkID); stale {
			att.SourceMatch = string(SourceChanged)
			att.StaleReason = reason
		}
	}

	for _, s := range in.Settlements {
		key := "settlement:" + s.ProgramID + "|" + s.TerminalOccurrenceID
		if seenKeys[key] {
			continue
		}
		seenKeys[key] = true
		if s.ToolCallID != "" {
			seenToolCalls[s.ToolCallID] = true
		}
		if s.ProgramID != "" {
			seenPrograms[s.ProgramID] = true
		}
		if s.ChildReceiptID != "" {
			seenReceiptIDs[s.ChildReceiptID] = true
		}
		checkRef := strings.TrimSpace(s.ToolCallID)
		if checkRef == "" {
			checkRef = strings.TrimSpace(s.ProgramID)
		}
		display := runeclamp.ClampBytes(strings.TrimSpace(screen(s.DisplayName)), 240)
		if display == "" {
			display = checkRef
		}
		subject := runeclamp.ClampBytes(strings.TrimSpace(screen(s.Subject)), 240)
		if subject == "" && s.ObjectiveID != "" {
			if row, ok := objByID[s.ObjectiveID]; ok && row.Verification != nil {
				subject = runeclamp.ClampBytes(strings.TrimSpace(screen(row.Verification.Objective.Artifact.Identity)), 240)
			}
		}
		prior := (!in.IntentBoundary.IsZero() && !s.SettledAt.IsZero() && s.SettledAt.Before(in.IntentBoundary)) ||
			(in.CurrentTurnID != "" && s.TurnID != "" && s.TurnID != in.CurrentTurnID)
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
			SourceMatch:        string(sourceMatch(s.SourceRevision, s.SourceRootDigest, in.CurrentRevision, in.CurrentRootDigest)),
			Coverage:           coverageForDisposition(disp),
			PriorUserIntent:    prior,
			DetailRef:          screenedDetailRef(s.DetailRef, screen),
			RefusalCode:        strings.TrimSpace(s.RefusalCode),
		}
		applyFreshness(&att, checkRef)
		candidates = append(candidates, summaryCandidate{
			key:        key,
			timestamp:  s.SettledAt,
			attempt:    att,
			hasVersion: s.SourceRevision != "" && s.SourceRootDigest != "",
		})
	}

	// Pending/running bound programs appear BEFORE terminal settlement with
	// execution_state: "running" and omitted observed_verdict (including after
	// a refusal while the process is still running).
	for _, b := range in.RunningBindings {
		if b.ProgramID != "" && seenPrograms[b.ProgramID] {
			continue
		}
		if b.ToolCallID != "" && seenToolCalls[b.ToolCallID] {
			continue
		}
		key := "running:" + b.ProgramID
		if b.ProgramID == "" {
			key = "running:" + b.ToolCallID
		}
		if seenKeys[key] {
			continue
		}
		seenKeys[key] = true
		if b.ProgramID != "" {
			seenPrograms[b.ProgramID] = true
		}
		if b.ToolCallID != "" {
			seenToolCalls[b.ToolCallID] = true
		}
		checkRef := strings.TrimSpace(b.ToolCallID)
		if checkRef == "" {
			checkRef = strings.TrimSpace(b.ProgramID)
		}
		display := runeclamp.ClampBytes(strings.TrimSpace(screen(b.DisplayName)), 240)
		if display == "" {
			display = checkRef
		}
		subject := runeclamp.ClampBytes(strings.TrimSpace(screen(b.Objective.Artifact.Identity)), 240)
		prior := (!in.IntentBoundary.IsZero() && !b.AdmittedAt.IsZero() && b.AdmittedAt.Before(in.IntentBoundary)) ||
			(in.CurrentTurnID != "" && b.Objective.TurnID != "" && b.Objective.TurnID != in.CurrentTurnID)
		disp := normalizeRunDisposition(b.RunDisposition)
		att := api.CompletionReportVerificationAttempt{
			CheckRef:        checkRef,
			DisplayName:     display,
			ObjectiveID:     b.Objective.ItemID,
			Subject:         subject,
			ObservedVersion: b.Objective.Artifact.Version,
			RunDisposition:  disp,
			ExecutionState:  "running",
			ObservedVerdict: "",
			SourceMatch:     string(sourceMatch(b.Objective.Artifact.Version, b.Objective.Artifact.Identity, in.CurrentRevision, in.CurrentRootDigest)),
			Coverage:        coverageForDisposition(disp),
			PriorUserIntent: prior,
		}
		candidates = append(candidates, summaryCandidate{
			key:        key,
			timestamp:  b.AdmittedAt,
			attempt:    att,
			hasVersion: b.Objective.Artifact.Version != "",
		})
	}

	// Progress history fallback for attempts without a verification_settlements row
	// (e.g., structural PDF checks, manual inspections, or legacy verify history).
	// Deduplicated durably via seenReceiptIDs (child_receipt_id) and seenToolCalls.
	for _, row := range objectives {
		v := row.Verification
		for i, h := range v.History {
			rid := strings.TrimSpace(h.Observation.ReceiptID)
			if rid != "" && (seenReceiptIDs[rid] || seenToolCalls[rid]) {
				continue
			}
			key := "history:" + row.ID + ":" + rid
			if rid == "" {
				key = "history:" + row.ID + ":" + strconv.Itoa(i)
			}
			if seenKeys[key] {
				continue
			}
			seenKeys[key] = true
			if rid != "" {
				seenReceiptIDs[rid] = true
			}
			prior := in.CurrentTurnID != "" && v.Objective.TurnID != "" && v.Objective.TurnID != in.CurrentTurnID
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
			subject := runeclamp.ClampBytes(strings.TrimSpace(screen(v.Objective.Artifact.Identity)), 240)
			display := runeclamp.ClampBytes(strings.TrimSpace(screen(row.Label)), 240)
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
			match := string(SourceUnknown)
			if v.Objective.Artifact.Kind == "source_tree" {
				match = string(sourceMatch(v.Objective.Artifact.Version, v.Objective.Artifact.Identity, in.CurrentRevision, in.CurrentRootDigest))
			} else if h.Decision.Reason != "unavailable_or_stale_subject" {
				match = string(SourceCurrent)
			} else {
				match = string(SourceChanged)
			}
			att := api.CompletionReportVerificationAttempt{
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
			}
			candidates = append(candidates, summaryCandidate{
				key:        key,
				timestamp:  v.DeclaredAt,
				attempt:    att,
				hasVersion: v.Objective.Artifact.Version != "",
			})
		}
	}

	// Evidence records for legacy rows without objective bindings, configured
	// project checks, and unbound source-check observations.
	for i, record := range in.Records {
		producer, _ := record.Artifacts["producer"].(string)
		isCheck, _ := record.Artifacts["is_check"].(bool)
		if record.TypedGateType() != evidence.GateTypeVerify || !isCheck || (producer != ProducerVerify && producer != ProducerCommand) {
			continue
		}
		checkID, _ := record.Artifacts["check_id"].(string)
		programID, _ := record.Artifacts["program_id"].(string)
		if checkID != "" && (seenToolCalls[checkID] || seenReceiptIDs[checkID]) {
			continue
		}
		if programID != "" && seenPrograms[programID] {
			continue
		}
		key := "evidence:" + checkID
		if checkID == "" {
			key = "evidence:idx:" + strconv.Itoa(i)
		}
		if seenKeys[key] {
			continue
		}
		seenKeys[key] = true
		if checkID != "" {
			seenToolCalls[checkID] = true
		}
		if programID != "" {
			seenPrograms[programID] = true
		}
		cmd, _ := record.Artifacts["command"].(string)
		cwd, _ := record.Artifacts["cwd"].(string)
		rev, _ := record.Artifacts["source_revision"].(string)
		rootDigest, _ := record.Artifacts["source_root_digest"].(string)
		intentID, _ := record.Artifacts["user_intent_id"].(string)
		disp := "observation"
		if strings.TrimSpace(in.ConfiguredVerifyCommand) != "" &&
			commandsurface.SameCommandLine(cmd, in.ConfiguredVerifyCommand) &&
			(strings.TrimSpace(cwd) == "" || strings.TrimSpace(cwd) == ".") {
			disp = "configured_project_check"
		}
		prior := (!in.IntentBoundary.IsZero() && record.GateAt().Before(in.IntentBoundary)) ||
			(in.CurrentTurnID != "" && intentID != "" && intentID != in.CurrentTurnID)
		checkRef := strings.TrimSpace(checkID)
		if checkRef == "" {
			checkRef = strings.TrimSpace(programID)
		}
		if checkRef == "" {
			checkRef = "check-" + strconv.Itoa(i+1)
		}
		display := runeclamp.ClampBytes(strings.TrimSpace(screen(cmd)), 240)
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
			DisplayName:     display,
			ObservedVersion: rev,
			RunDisposition:  disp,
			ExecutionState:  "executed",
			ObservedVerdict: normalizeObservedVerdict(record.GateVerdict),
			ExitCode:        exitCode,
			SourceMatch:     string(sourceMatch(rev, rootDigest, in.CurrentRevision, in.CurrentRootDigest)),
			Coverage:        coverageForDisposition(disp),
			PriorUserIntent: prior,
		}
		applyFreshness(&att, checkID)
		candidates = append(candidates, summaryCandidate{
			key:        key,
			timestamp:  record.GateAt(),
			attempt:    att,
			hasVersion: rev != "" && rootDigest != "",
		})
	}

	if requested == nil && len(candidates) == 0 {
		return nil
	}

	// Sort across ALL owners by actual occurrence timestamp ascending with
	// deterministic tie-break so older history never outranks newer settlements.
	slices.SortStableFunc(candidates, func(a, b summaryCandidate) int {
		if !a.timestamp.Equal(b.timestamp) {
			if a.timestamp.Before(b.timestamp) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.key, b.key)
	})
	for i := range candidates {
		candidates[i].seq = i + 1
	}

	// 3. Three-pass bounded selection (max 6 attempts).
	selected := make(map[string]bool, MaxSummaryAttempts)
	pass1Seq := make(map[string]int, len(objectives))
	attempts := make([]api.CompletionReportVerificationAttempt, 0, MaxSummaryAttempts)

	// Pass 1: last executed exact check per reported objective before recency truncation.
	// No prior-intent, wrong-revision, or unknown-version receipt may win a current exact slot.
	for _, row := range objectives {
		if len(attempts) >= MaxSummaryAttempts {
			break
		}
		wantVersion := row.Verification.Objective.Artifact.Version
		bestIdx := -1
		for i := len(candidates) - 1; i >= 0; i-- {
			c := candidates[i]
			if c.attempt.ObjectiveID != row.ID || c.attempt.RunDisposition != "exact" || c.attempt.ExecutionState != "executed" {
				continue
			}
			if c.attempt.PriorUserIntent {
				continue
			}
			if wantVersion != "" && (c.attempt.ObservedVersion == "" || c.attempt.ObservedVersion != wantVersion) {
				continue
			}
			bestIdx = i
			break
		}
		if bestIdx >= 0 && !selected[candidates[bestIdx].key] {
			selected[candidates[bestIdx].key] = true
			pass1Seq[row.ID] = candidates[bestIdx].seq
			attempts = append(attempts, candidates[bestIdx].attempt)
		}
	}

	// Pass 2: latest subsequent distinct attempt per reported objective (e.g., later blocked rerun or running check).
	for _, row := range objectives {
		if len(attempts) >= MaxSummaryAttempts {
			break
		}
		afterSeq := pass1Seq[row.ID]
		bestIdx := -1
		for i := len(candidates) - 1; i >= 0; i-- {
			c := candidates[i]
			if c.attempt.ObjectiveID != row.ID || selected[c.key] {
				continue
			}
			if afterSeq > 0 && c.seq < afterSeq {
				continue
			}
			bestIdx = i
			break
		}
		if bestIdx >= 0 {
			selected[candidates[bestIdx].key] = true
			attempts = append(attempts, candidates[bestIdx].attempt)
		}
	}

	// Pass 3: fill remaining slots up to MaxSummaryAttempts newest first.
	for i := len(candidates) - 1; i >= 0 && len(attempts) < MaxSummaryAttempts; i-- {
		c := candidates[i]
		if selected[c.key] {
			continue
		}
		selected[c.key] = true
		attempts = append(attempts, c.attempt)
	}

	omitted := len(candidates) - len(attempts)
	if omitted < 0 {
		omitted = 0
	}
	return &api.CompletionReportVerificationSummary{
		RequestedCheck: requested,
		Attempts:       attempts,
		OmittedCount:   omitted,
	}
}

// VerificationSummary builds the host-authored verification summary for a session.
func (m *Service) VerificationSummary(ctx context.Context, sess *api.Session, history []api.Message) *api.CompletionReportVerificationSummary {
	if m == nil || sess == nil {
		return nil
	}
	rootID := sessiontree.RootID(ctx, m.sessionStore, sess.ID)
	if strings.TrimSpace(rootID) == "" {
		rootID = sess.ID
	}
	var objectives []progress.Row
	if m.progressStore != nil {
		if snap, err := m.progressStore.Snapshot(ctx, rootID); err == nil {
			objectives = snap.Rows
		}
	}
	var settlements []invocation.VerificationSettlement
	var runningBindings []invocation.ProgramObjectiveBinding
	if m.settlements != nil {
		if loaded, err := m.settlements.ListVerificationSettlements(ctx, rootID); err == nil {
			settlements = loaded
		}
		if pendingReader, ok := m.settlements.(PendingBindingReader); ok {
			if loaded, err := pendingReader.ListPendingProgramObjectives(ctx, rootID); err == nil {
				runningBindings = loaded
			}
		}
	}
	var records []evidence.Record
	if m.evidenceStore != nil {
		if loaded, err := m.ReadSourceRecords(ctx, sess); err == nil {
			records = loaded
		}
	}
	configured := ""
	if m.verifyConfig != nil && m.workspace != nil {
		configured = strings.TrimSpace(m.verifyConfig.VerifyTestCommand(m.workspace.SettingsPath(ctx, sess)))
	}
	rev, rootDigest := m.Revision(ctx, m.SourceEvidenceRoot(ctx, sess))
	currentTurnID := ""
	if msg, ok := api.LastUserIntentMessage(history); ok {
		currentTurnID = msg.ID
	}
	screen := func(s string) string {
		if m.transcript == nil || s == "" {
			return s
		}
		return m.transcript.ScreenText(ctx, s)
	}
	freshness := func(checkID string) (bool, string) {
		if checkStaleByObservation(m, ctx, sess, checkID) {
			return true, "observed_file_change"
		}
		return false, ""
	}
	return BuildVerificationSummary(SummaryInput{
		Objectives:              objectives,
		Settlements:             settlements,
		RunningBindings:         runningBindings,
		Records:                 records,
		ConfiguredVerifyCommand: configured,
		CurrentRevision:         rev,
		CurrentRootDigest:       rootDigest,
		IntentBoundary:          boundaryTime(history),
		CurrentTurnID:           currentTurnID,
		Screen:                  screen,
		Freshness:               freshness,
	})
}

func effectiveObjectivePriority(v *progress.VerificationRecord, currentRev, currentRoot string) int {
	if v == nil {
		return 1
	}
	status := v.Decision.Status
	if status == "verified" && v.Objective.Artifact.Kind == "source_tree" {
		if sourceMatch(v.Objective.Artifact.Version, v.Objective.Artifact.Identity, currentRev, currentRoot) != SourceCurrent {
			// A stale or unknown-source verified objective cannot masquerade as current verified.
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
