package verification

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/promptresult"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

// VerifyConfigResolver supplies a project's declared verify command.
type VerifyConfigResolver interface {
	VerifyTestCommand(projectDir string) string
}

// VerifySlot groups test evidence for a run.
const VerifySlot = "tests"

// SetEvidenceStore wires the run-keyed inspector evidence store for verify gating.
func (m *Service) SetEvidenceStore(s inspector.EvidenceStore) {
	if m != nil {
		m.evidenceStore = s
	}
}

// SetVerifyConfig supplies the project's selected test command.
func (m *Service) SetVerifyConfig(r VerifyConfigResolver) {
	if m != nil {
		m.verifyConfig = r
	}
}

func (m *Service) RecordSourceRunEvidence(
	ctx context.Context,
	sessionID string,
	sess *api.Session,
	tool string,
	run tools.SourceRunCapture,
) {
	if m == nil || m.evidenceStore == nil || sess == nil {
		return
	}
	if tool != ProducerVerify && tool != ProducerCommand {
		return
	}
	if strings.TrimSpace(run.Command) == "" {
		return
	}
	if sessionID == "" || sess.ID != sessionID {
		return
	}
	m.RecordSourceRunTerminal(ctx, sess, "", tool, run, time.Now().UTC())
}

const (
	// ProducerVerify names records made while verify was a tool.
	ProducerVerify  = "verify"
	ProducerCommand = "command"
)

func (m *Service) RecordSourceRunTerminal(
	ctx context.Context,
	sess *api.Session,
	runID, producer string,
	run tools.SourceRunCapture,
	recordedAt time.Time,
) {
	if m == nil || m.evidenceStore == nil || sess == nil {
		return
	}
	command := strings.TrimSpace(run.Command)
	if command == "" {
		return
	}
	if producer != ProducerVerify && producer != ProducerCommand {
		return
	}
	if strings.TrimSpace(runID) == "" {
		runID = sessiontree.Root(sess)
		if runID == "" {
			slog.WarnContext(ctx, "Cannot locate verification records", "session_id", sess.ID)
			return
		}
	}
	// Evidence persistence screens literal credentials independently of the transcript.
	command = m.transcript.ScreenText(ctx, command)
	rec := evidence.Record{
		GateType:    string(evidence.GateTypeVerify),
		RunID:       runID,
		Slot:        VerifySlot,
		GateVerdict: string(verifyVerdict(run.Verdict)),
		Artifacts: map[string]any{
			"check_id":   run.CheckID,
			"session_id": sess.ID,
			"is_check":   run.IsCheck,
			"command":    command,
			"exit_code":  run.ExitCode,
			"producer":   producer,
			"cwd":        run.Cwd,
		},
		RecordedAt: recordedAt.UTC().Format(time.RFC3339Nano),
	}
	if jobID := workercontext.Job(ctx); jobID != "" {
		rec.Artifacts["worker_job_id"] = jobID
	}
	if run.ProgramID != "" {
		rec.Artifacts["verdict_scope"] = "program"
		if run.IsCheck {
			rec.Artifacts["verdict_scope"] = "check"
		}
		rec.Artifacts["program_id"] = run.ProgramID
	}
	rec.Artifacts["source_revision"] = run.SourceRevision
	rec.Artifacts["source_root_digest"] = run.SourceRootDigest
	if intentID := strings.TrimSpace(run.UserIntentID); intentID != "" {
		rec.Artifacts["user_intent_id"] = intentID
	}
	root := m.EvidenceRootFor(sess)
	if root != "" {
		if err := m.evidenceStore.Append(ctx, root, rec); err != nil {
			slog.ErrorContext(ctx, "Record verification evidence", "session_id", sess.ID, "error", err)
		}
	}
	if verifyVerdict(run.Verdict) == evidence.GateVerdictPassed {
		autoBindPassingRun(m, ctx, sess, run.CheckID, run.SourceRevision, run.VerificationStart)
	}
	if m.onSourceRun != nil {
		m.onSourceRun(ctx, sess, producer, run)
	}
}

// SourceVerifyCommand resolves the project check independently of the execution tool.
func (m *Service) SourceVerifyCommand(ctx context.Context, projectDir string) string {
	if m == nil || m.verifyConfig == nil {
		return ""
	}
	return strings.TrimSpace(m.verifyConfig.VerifyTestCommand(projectDir))
}

func (m *Service) sourceEvidenceRoot(ctx context.Context, sess *api.Session) (string, error) {
	if m == nil || sess == nil {
		return "", nil
	}
	if m.workerQueue != nil && sess.IsWorkerChild() {
		task, ok, err := m.workerQueue.ReadTask(ctx, workercontext.Job(ctx))
		if err != nil {
			return "", err
		}
		if ok && task != nil {
			if root := strings.TrimSpace(task.WorkspaceRoot); root != "" {
				return root, nil
			}
		}
	}
	var root string
	if m.workspace != nil {
		var err error
		root, err = m.workspace.ActivePath(ctx, sess)
		if err != nil {
			return "", err
		}
	}
	if strings.TrimSpace(root) == "" {
		root = sess.WorkspacePath
	}
	return strings.TrimSpace(root), nil
}

// SessionRevision leaves the revision unknown if the session's source cannot be established.
func (m *Service) SessionRevision(ctx context.Context, sess *api.Session) (string, string) {
	root, err := m.sourceEvidenceRoot(ctx, sess)
	if err != nil {
		return "", ""
	}
	return m.Revision(ctx, root)
}

// FolderContents identifies the contents of every folder the session works in, in
// order. known is false when any attached folder's contents cannot be identified.
func (m *Service) FolderContents(ctx context.Context, sess *api.Session) (contents []string, known bool, err error) {
	active, err := m.sourceEvidenceRoot(ctx, sess)
	if err != nil {
		return nil, false, err
	}
	var folders []string
	if active != "" {
		folders = append(folders, active)
	}
	if !sess.IsWorkerChild() && m.workspace != nil {
		roots, err := m.workspace.Roots(ctx, sess)
		if err != nil {
			return nil, false, err
		}
		for _, root := range roots {
			if root.Path != "" && !slices.Contains(folders, root.Path) {
				folders = append(folders, root.Path)
			}
		}
	}
	contents = make([]string, len(folders))
	known = true
	for i, folder := range folders {
		rev, _ := sourceledger.VerificationIdentity(sourceledger.FailureSourceSnapshot(ctx, m.sourceObservations, folder))
		if rev == "" {
			known = false
		}
		contents[i] = rev
	}
	return contents, known, nil
}

// EvidenceRootFor returns the host data dir when the session has a project_id.
func (m *Service) EvidenceRootFor(sess *api.Session) string {
	if sess == nil {
		return ""
	}
	if root := project.HostDataDir(m.dataDir, sess.ProjectID); root != "" {
		_, _ = project.EnsureHostDataDir(m.dataDir, sess.ProjectID)
		return root
	}
	return ""
}

func BackgroundOutcome(completion bgprocess.Completion) string {
	verdict, _ := completion.TerminationReason.Verdict(completion.BoundaryRefusal, completion.ExitCode == 0 && completion.Failure == nil)
	return verdict
}

func verifyVerdict(outcome string) evidence.GateVerdict {
	switch outcome {
	case api.SourceVerdictUnverifiable:
		return evidence.GateVerdictUnverifiable
	case api.SourceVerdictPassed:
		return evidence.GateVerdictPassed
	case api.SourceVerdictFailed:
		return evidence.GateVerdictFailed
	}
	return evidence.GateVerdictUnverifiable
}

// MaxAttemptsPerRun bounds repair attempts.
const MaxAttemptsPerRun = 3

func (m *Service) WorkflowGateState(
	ctx context.Context,
	sess *api.Session,
	history []api.Message,
) (required, passed, repair, unverified bool) {
	if sess == nil {
		return false, false, false, false
	}
	required, err := m.RequiresPhaseVerify(ctx, sess.ID)
	if err != nil {
		slog.ErrorContext(ctx, "Read whether the phase needs verification; the check stays unmet", "session_id", sess.ID, "error", err)
		return true, false, false, false
	}
	if !required {
		return false, false, false, false
	}
	passed, repair, unverified, err = m.GateState(ctx, sess, history)
	if err != nil {
		slog.ErrorContext(ctx, "Read verification evidence; the check stays unmet", "session_id", sess.ID, "error", err)
		return true, false, false, false
	}
	return true, passed, repair, unverified
}

var errSourceUnidentified = errors.New("current source could not be identified")

// SourceGateEvaluation is the single host evaluation of source verification
// state shared by phase guard, evidence guard, and final report eligibility.
type SourceGateEvaluation struct {
	Required             bool
	Passed               bool
	Repair               bool
	Exhausted            bool
	CurrentFailed        bool
	ExecutionUnavailable bool
	BlockerKey           string
}

// HasSourceBlocker reports a host-observed source verification blocker:
// either a current settled failed/unverifiable check or a genuine lack of
// callable and requestable verification execution tools.
func (e SourceGateEvaluation) HasSourceBlocker() bool {
	return e.Required && !e.Passed && (e.CurrentFailed || e.ExecutionUnavailable)
}

// OnlySourceVerifyOpenLeaves reports whether every open workflow gate leaf
// requires source verification according to the workflow leaf definition.
func OnlySourceVerifyOpenLeaves(leaves []string) bool {
	if len(leaves) == 0 {
		return false
	}
	for _, leaf := range leaves {
		if workflowdef.LeafEvidenceRequirement(leaf) != string(evidence.GateTypeVerify) {
			return false
		}
	}
	return true
}

// AllowsBlockedSourceVerifyLeaves is the single shared predicate authorizing a
// blocked report to leave only required source-verification gate leaves open.
func AllowsBlockedSourceVerifyLeaves(disp *promptresult.EligibilityDisposition, openLeaves []string) bool {
	return disp != nil && disp.AllowsBlockedReport() && disp.SourceVerifyBlocked && OnlySourceVerifyOpenLeaves(openLeaves)
}

// EvaluateSourceGate computes the single host source-verification evaluation
// for phase guard, evidence guard, and final report eligibility. Read failures
// return an error so callers keep verification state unknown.
func (m *Service) EvaluateSourceGate(ctx context.Context, sess *api.Session, history []api.Message) (SourceGateEvaluation, error) {
	if m == nil || sess == nil {
		return SourceGateEvaluation{}, nil
	}
	required, err := m.RequiresPhaseVerify(ctx, sess.ID)
	if err != nil {
		return SourceGateEvaluation{Required: true}, err
	}
	if !required {
		return SourceGateEvaluation{}, nil
	}
	if len(history) == 0 && m.transcriptStore != nil {
		history, err = m.transcriptStore.GetMessages(ctx, sess.ID)
		if err != nil {
			return SourceGateEvaluation{Required: true}, fmt.Errorf("read verification transcript: %w", err)
		}
	}
	passed, repair, exhausted, currentFailed, failedKey, err := m.evaluateGateEvidence(ctx, sess, history)
	if err != nil {
		return SourceGateEvaluation{Required: true}, err
	}
	execUnavailable := verificationExecutionUnavailable(toolreach.FromContext(ctx))
	eval := SourceGateEvaluation{
		Required:             true,
		Passed:               passed,
		Repair:               repair,
		Exhausted:            exhausted,
		CurrentFailed:        currentFailed,
		ExecutionUnavailable: execUnavailable,
	}
	if eval.HasSourceBlocker() {
		eval.BlockerKey = composeSourceBlockerKey(failedKey, execUnavailable)
	}
	return eval, nil
}

func verificationExecutionUnavailable(reach toolreach.Request) bool {
	if !reach.Known() {
		return false
	}
	return reach.Status(ProducerCommand) == toolreach.Absent || !reach.ProgramMode(commandprogram.CheckCommand, "always")
}

// GateState evaluates source-run evidence for the current run. An error means
// the evidence, or the source it must match, could not be read, so the run has
// neither passed nor failed.
func composeSourceBlockerKey(failedKey string, execUnavailable bool) string {
	switch {
	case failedKey != "" && execUnavailable:
		return failedKey + ";exec_unavailable"
	case failedKey != "":
		return failedKey
	case execUnavailable:
		return "exec_unavailable"
	default:
		return ""
	}
}

type sourceGateOutcome struct {
	passed   bool
	checkID  string
	verdict  string
	revision string
	root     string
}

func (m *Service) GateState(ctx context.Context, sess *api.Session, history []api.Message) (passed, repair, unverified bool, err error) {
	passed, repair, unverified, _, _, err = m.evaluateGateEvidence(ctx, sess, history)
	return passed, repair, unverified, err
}

func (m *Service) evaluateGateEvidence(ctx context.Context, sess *api.Session, history []api.Message) (passed, repair, unverified, currentFailed bool, failedKey string, err error) {
	if m == nil || m.evidenceStore == nil || sess == nil {
		return false, false, false, false, "", nil
	}
	declared := ""
	if m.verifyConfig != nil {
		projectDir, err := m.workspace.SettingsPath(ctx, sess)
		if err != nil {
			return false, false, false, false, "", err
		}
		declared = strings.TrimSpace(m.verifyConfig.VerifyTestCommand(projectDir))
	}
	bound, currentTurnID := currentIntentBoundary(history)
	var currentRevision, currentRootDigest string
	records, err := m.ReadSourceRecords(ctx, sess)
	if err != nil {
		return false, false, false, false, "", fmt.Errorf("read verification evidence: %w", err)
	}
	attempts := 0
	seen := make(map[string]bool)
	latest := make(map[string]sourceGateOutcome)
	for _, rec := range records {
		if rec.TypedGateType() != evidence.GateTypeVerify || isPriorTurnVerifyRecord(rec, bound, currentTurnID) {
			continue
		}
		producer, _ := rec.Artifacts["producer"].(string)
		cmd, _ := rec.Artifacts["command"].(string)
		if producer != ProducerVerify && producer != ProducerCommand {
			continue
		}
		isCheck, _ := rec.Artifacts["is_check"].(bool)
		if !isCheck && !(declared != "" && commandsurface.SameCommandLine(cmd, declared)) {
			continue
		}
		checkID, _ := rec.Artifacts["check_id"].(string)
		if checkID != "" && seen[checkID] {
			continue
		}
		seen[checkID] = true
		if declared != "" {
			cwd, _ := rec.Artifacts["cwd"].(string)
			if !commandsurface.SameCommandLine(cmd, declared) || cwd != "." {
				continue
			}
		}
		// Settle once, only when there is an eligible check to compare.
		var root string
		if attempts == 0 {
			var rootErr error
			root, rootErr = m.sourceEvidenceRoot(ctx, sess)
			if rootErr != nil {
				return false, false, false, false, "", fmt.Errorf("resolve verification workspace root: %w", rootErr)
			}
			currentRevision, currentRootDigest = m.Revision(ctx, root)
		}
		attempts++
		revision, _ := rec.Artifacts["source_revision"].(string)
		rootDigest, _ := rec.Artifacts["source_root_digest"].(string)
		cwd, _ := rec.Artifacts["cwd"].(string)
		if revision == "" && rec.GateVerdict != string(evidence.GateVerdictPassed) {
			// What it ran on is not known, so an earlier result no longer stands.
			delete(latest, commandsurface.CheckKey(cmd, cwd))
			continue
		}
		if currentRevision == "" || currentRootDigest == "" || revision != currentRevision || rootDigest != currentRootDigest {
			continue
		}
		if root == "" {
			var rootErr error
			root, rootErr = m.sourceEvidenceRoot(ctx, sess)
			if rootErr != nil {
				continue
			}
		}
		if m.checkStaleByObservation(ctx, sess, root, checkID) {
			continue
		}
		latest[commandsurface.CheckKey(cmd, cwd)] = sourceGateOutcome{
			passed:   rec.GateVerdict == string(evidence.GateVerdictPassed),
			checkID:  checkID,
			verdict:  rec.GateVerdict,
			revision: revision,
			root:     rootDigest,
		}
	}
	passed = len(latest) > 0
	var failedParts []string
	for key, outcome := range latest {
		if !outcome.passed {
			currentFailed = true
			failedParts = append(failedParts, fmt.Sprintf("%s@%s/%s:%s=%s", key, outcome.revision, outcome.root, outcome.checkID, outcome.verdict))
		}
		passed = passed && outcome.passed
	}
	slices.Sort(failedParts)
	failedKey = strings.Join(failedParts, ";")
	switch {
	case passed:
		return true, false, false, false, "", nil
	case attempts > 0 && (currentRevision == "" || currentRootDigest == ""):
		return false, false, false, false, "", errSourceUnidentified
	case attempts >= MaxAttemptsPerRun:
		return false, false, true, currentFailed, failedKey, nil
	case attempts > 0:
		return false, true, false, currentFailed, failedKey, nil
	default:
		return false, false, false, false, "", nil
	}
}

func (m *Service) Revision(ctx context.Context, root string) (string, string) {
	if m.verificationSource != nil {
		return m.verificationSource(ctx, root)
	}
	return sourceledger.VerificationState(ctx, m.sourceObservations, root)
}

// boundaryTime is the current user-intent boundary; older evidence does not count.
func boundaryTime(history []api.Message) time.Time {
	bound, _ := currentIntentBoundary(history)
	return bound
}

// currentIntentBoundary returns the timestamp and message ID of the current user-intent turn.
func currentIntentBoundary(history []api.Message) (time.Time, string) {
	if message, ok := api.LastUserIntentMessage(history); ok {
		return message.CreatedAt, strings.TrimSpace(message.ID)
	}
	return time.Time{}, ""
}

// isPriorTurnVerifyRecord reports whether rec belongs to an earlier user-intent turn,
// either because it finished before intentBoundary or because it was started under a
// different user_intent_id than currentTurnID. Both gate evaluation and summary
// projection use this single predicate.
func isPriorTurnVerifyRecord(rec evidence.Record, intentBoundary time.Time, currentTurnID string) bool {
	if !intentBoundary.IsZero() && rec.GateAt().Before(intentBoundary) {
		return true
	}
	intentID, _ := rec.Artifacts["user_intent_id"].(string)
	intentID = strings.TrimSpace(intentID)
	currentTurnID = strings.TrimSpace(currentTurnID)
	return currentTurnID != "" && intentID != "" && intentID != currentTurnID
}
