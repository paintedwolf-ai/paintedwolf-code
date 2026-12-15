package verification

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/runeclamp"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/pkg/api"
)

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

	objectives, objByID := prioritizeObjectives(in.Objectives, in.CurrentTurnID, in.CurrentRevision, in.CurrentRootDigest)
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

	candidates := collectSummaryCandidates(in, objectives, objByID, screen)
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

	attempts := selectBoundedAttempts(objectives, candidates)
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

func prioritizeObjectives(rows []progress.Row, currentTurnID, currentRev, currentRoot string) ([]progress.Row, map[string]progress.Row) {
	objectives := make([]progress.Row, 0, len(rows))
	objByID := make(map[string]progress.Row, len(rows))
	for _, row := range rows {
		if row.Verification == nil {
			continue
		}
		objectives = append(objectives, row)
		objByID[row.ID] = row
	}
	slices.SortStableFunc(objectives, func(a, b progress.Row) int {
		aPrior := currentTurnID != "" && a.Verification.Objective.TurnID != "" && a.Verification.Objective.TurnID != currentTurnID
		bPrior := currentTurnID != "" && b.Verification.Objective.TurnID != "" && b.Verification.Objective.TurnID != currentTurnID
		if aPrior != bPrior {
			if aPrior {
				return 1
			}
			return -1
		}
		pa := effectiveObjectivePriority(a.Verification, currentRev, currentRoot)
		pb := effectiveObjectivePriority(b.Verification, currentRev, currentRoot)
		if pa != pb {
			return pa - pb
		}
		return 0
	})
	return objectives, objByID
}

func selectBoundedAttempts(objectives []progress.Row, candidates []summaryCandidate) []api.CompletionReportVerificationAttempt {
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
	return attempts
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
		if reconciler, ok := m.settlements.(TerminalReconciler); ok {
			if err := ReconcileTerminalObjectives(ctx, rootID, reconciler, m.progressStore); err != nil {
				slog.WarnContext(ctx, "reconcile terminal verification objectives", "session_id", rootID, "error", err)
			}
		}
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
	if !hasVerificationObjective(objectives) && len(settlements) == 0 && len(runningBindings) == 0 && len(records) == 0 {
		return nil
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

func hasVerificationObjective(rows []progress.Row) bool {
	for _, row := range rows {
		if row.Verification != nil {
			return true
		}
	}
	return false
}

// CurrentFailedVerificationRowIDs returns the set of pending progress row IDs
// whose host-recorded source_tree verification objective has a positive,
// current (non-stale) failed decision backed by both a receipt identity and a
// matching current failed durable settlement. Missing settlement reader, lookup
// errors, unrecognized artifacts, or stale evidence all fail closed.
func (m *Service) CurrentFailedVerificationRowIDs(ctx context.Context, sess *api.Session, snap progress.Snapshot) map[string]struct{} {
	if m == nil || sess == nil || m.settlements == nil || len(snap.Rows) == 0 {
		return nil
	}
	var candidates []progress.Row
	for _, row := range snap.Rows {
		if row.State != progress.ProgressStatePending || row.Verification == nil {
			continue
		}
		id := strings.TrimSpace(row.ID)
		obj := row.Verification.Objective
		if id == "" ||
			strings.TrimSpace(obj.ItemID) != id ||
			strings.TrimSpace(obj.SessionID) == "" ||
			strings.TrimSpace(obj.TurnID) == "" ||
			obj.Artifact.Kind != "source_tree" ||
			!strings.EqualFold(strings.TrimSpace(row.Verification.Decision.Status), "failed") ||
			strings.TrimSpace(row.Verification.Decision.ReceiptID) == "" {
			continue
		}
		candidates = append(candidates, row)
	}
	if len(candidates) == 0 {
		return nil
	}
	currentRev, currentRoot := m.Revision(ctx, m.SourceEvidenceRoot(ctx, sess))
	if strings.TrimSpace(currentRev) == "" && strings.TrimSpace(currentRoot) == "" {
		return nil
	}
	rootID := sessiontree.RootID(ctx, m.sessionStore, sess.ID)
	if strings.TrimSpace(rootID) == "" {
		rootID = sess.ID
	}
	settlements, err := m.settlements.ListVerificationSettlements(ctx, rootID)
	if err != nil {
		return nil
	}
	var out map[string]struct{}
	for _, row := range candidates {
		id := strings.TrimSpace(row.ID)
		obj := row.Verification.Objective
		if strings.TrimSpace(obj.SessionID) != rootID {
			continue
		}
		receiptID := strings.TrimSpace(row.Verification.Decision.ReceiptID)
		if sourceMatch(obj.Artifact.Version, obj.Artifact.Identity, currentRev, currentRoot) != SourceCurrent {
			continue
		}
		if !hasCurrentFailedSettlement(settlements, rootID, obj, receiptID, currentRev, currentRoot) {
			continue
		}
		if out == nil {
			out = make(map[string]struct{})
		}
		out[id] = struct{}{}
	}
	return out
}

func hasCurrentFailedSettlement(
	settlements []invocation.VerificationSettlement,
	rootID string,
	obj progress.VerificationObjective,
	receiptID, currentRev, currentRoot string,
) bool {
	wantItem := strings.TrimSpace(obj.ItemID)
	wantSession := strings.TrimSpace(obj.SessionID)
	wantTurn := strings.TrimSpace(obj.TurnID)
	for _, s := range settlements {
		if strings.TrimSpace(s.RootSessionID) != rootID ||
			strings.TrimSpace(s.SessionID) != wantSession ||
			strings.TrimSpace(s.TurnID) != wantTurn ||
			strings.TrimSpace(s.ObjectiveID) != wantItem {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(s.RunDisposition), "exact") {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(s.ExecutionState), "executed") {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(s.ObjectiveDecision), "failed") {
			continue
		}
		if strings.TrimSpace(s.ChildReceiptID) != receiptID {
			continue
		}
		if sourceMatch(s.SourceRevision, s.SourceRootDigest, currentRev, currentRoot) == SourceCurrent {
			return true
		}
	}
	return false
}
