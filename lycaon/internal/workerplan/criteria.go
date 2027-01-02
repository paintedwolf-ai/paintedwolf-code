package workerplan

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

// Typed criteria a planned worker's result is checked against.
const (
	criterionJobComplete    = "job:complete"
	criterionSummaryPresent = "summary:present"
	criterionFileModified   = "file:modified:"
	criterionTestPass       = "test:pass:"
)

// Why a criterion did not pass.
const (
	detailRoundIncomplete = "round_incomplete"
	detailSummaryEmpty    = "summary_empty"
	detailFileUnmodified  = "file_unmodified"
	detailRunFailed       = "run_failed"
	detailRunMissing      = "run_missing"
	detailRunUnreadable   = "run_unreadable"
	detailTargetEmpty     = "target_empty"
)

type gitDiffAdapter struct {
	mgr *git.Manager
}

// NewGitDiffAdapter adapts mgr to GitDiffReader. A folder outside Git has no
// diff: the round's own change report decides file criteria there.
func NewGitDiffAdapter(mgr *git.Manager) GitDiffReader {
	return gitDiffAdapter{mgr: mgr}
}

func (g gitDiffAdapter) HasUncommittedDiff(ctx context.Context, projectDir, path string) (bool, error) {
	diff, err := g.mgr.Diff(ctx, projectDir, git.GitDiffOpts{Paths: []string{path}})
	if errors.Is(err, git.ErrNotRepository) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(diff) != "", nil
}

func (g gitDiffAdapter) DiffFromRef(ctx context.Context, projectDir, baseSHA, path string) (bool, error) {
	modified, err := g.mgr.DiffFromRef(ctx, projectDir, baseSHA, path)
	if errors.Is(err, git.ErrNotRepository) {
		return false, nil
	}
	return modified, err
}

// DeliveryInput is what a round delivered, for criteria evaluation.
type DeliveryInput struct {
	Worker        workerrecords.Worker
	Job           *api.WorkerTask
	ProjectDir    string
	JobComplete   bool
	Summary       string
	ModifiedPaths []string
	SurveyError   error
	CheckError    error
	ChangeReport  *api.WorkerChangeReport
	Recorded      []workerrecords.CriterionOutcome
}

// EvaluateRoundDelivery uses the worker that ran the job being settled.
func (s *Service) EvaluateRoundDelivery(ctx context.Context, in DeliveryInput) ([]workerrecords.CriterionOutcome, error) {
	if in.Job == nil {
		return nil, ErrIncomplete
	}
	round, ok, err := s.records.RoundByJob(ctx, in.Job.ID)
	if err != nil || !ok {
		return nil, err
	}
	in.Worker, err = s.records.Worker(ctx, coordinator(in.Job.ParentSessionID), round.WorkerID)
	if err != nil {
		return nil, err
	}
	return s.EvaluateCriteria(ctx, in)
}

// EvaluateCriteria evaluates every typed criterion declared on in.Worker.
// A criterion of no known type passes: the host has nothing to check.
func (s *Service) EvaluateCriteria(ctx context.Context, in DeliveryInput) ([]workerrecords.CriterionOutcome, error) {
	if len(in.Worker.Criteria) == 0 {
		return nil, nil
	}
	paths := in.ModifiedPaths
	if in.SurveyError != nil {
		paths = nil
	}
	changed := collectModifiedPaths(paths, in.ChangeReport)
	recorded := make(map[string]workerrecords.CriterionOutcome, len(in.Recorded))
	for _, previous := range in.Recorded {
		recorded[previous.Criterion] = previous
	}
	var checks []workercompletion.WorkerInvocationReceipt
	var checkErr error
	loaded := false
	out := make([]workerrecords.CriterionOutcome, 0, len(in.Worker.Criteria))
	for _, criterion := range in.Worker.Criteria {
		var detail string
		cmd, test := strings.CutPrefix(criterion, criterionTestPass)
		switch {
		case test && recorded[criterion].Detail == detailRunUnreadable:
			// Later receipts cannot establish what was readable at delivery.
			detail = detailRunUnreadable
		case test:
			if !loaded {
				checks, checkErr = s.deliveryChecks(ctx, in)
				loaded = true
			}
			detail = checkTestPass(cmd, checks, checkErr)
		case len(recorded) != 0:
			if previous, ok := recorded[criterion]; ok {
				out = append(out, previous)
			}
			continue
		default:
			var err error
			detail, err = s.evaluateOne(ctx, criterion, in, changed)
			if err != nil {
				return nil, err
			}
		}
		out = append(out, workerrecords.CriterionOutcome{Criterion: criterion, Passed: detail == "", Detail: detail})
	}
	return out, nil
}

// evaluateOne returns why criterion did not pass, or "" when it passed.
func (s *Service) evaluateOne(ctx context.Context, criterion string, in DeliveryInput, changed []string) (string, error) {
	switch {
	case criterion == criterionJobComplete:
		if !in.JobComplete {
			return detailRoundIncomplete, nil
		}
	case criterion == criterionSummaryPresent:
		if strings.TrimSpace(in.Summary) == "" {
			return detailSummaryEmpty, nil
		}
	case strings.HasPrefix(criterion, criterionFileModified):
		return s.checkFileModified(ctx, strings.TrimPrefix(criterion, criterionFileModified), in, changed)
	}
	return "", nil
}

// checkFileModified passes when the round changed target, or the workspace
// differs from the plan's base commit at target.
func (s *Service) checkFileModified(ctx context.Context, target string, in DeliveryInput, changed []string) (string, error) {
	cleaned := cleanPaths([]string{target})
	if len(cleaned) == 0 {
		return detailTargetEmpty, nil
	}
	want := cleaned[0]
	for _, path := range changed {
		if pathglob.Covers(want, path) {
			return "", nil
		}
	}
	if in.SurveyError != nil {
		return "", in.SurveyError
	}
	if in.ProjectDir == "" {
		return detailFileUnmodified, nil
	}
	modified, err := s.gitDiff.HasUncommittedDiff(ctx, in.ProjectDir, want)
	if err != nil {
		return "", err
	}
	if !modified && in.Worker.BaseSHA != "" {
		if modified, err = s.gitDiff.DiffFromRef(ctx, in.ProjectDir, in.Worker.BaseSHA, want); err != nil {
			return "", err
		}
	}
	if !modified {
		return detailFileUnmodified, nil
	}
	return "", nil
}

// The same receipt IDs and source identity must still support a pass at
// closeout, including when delivery recorded a pass before IDs were stored.
func (s *Service) deliveryChecks(ctx context.Context, in DeliveryInput) ([]workercompletion.WorkerInvocationReceipt, error) {
	if in.CheckError != nil {
		return nil, in.CheckError
	}
	if in.Job == nil || in.Job.ChildSessionID == "" || in.Job.ID == "" || in.ChangeReport == nil || len(in.ChangeReport.SettledCheckIds) == 0 {
		return nil, nil
	}
	proof, err := s.checks.WorkerJobChecks(ctx, in.Job)
	if err != nil {
		slog.WarnContext(ctx, "evaluate round criteria", "job_id", in.Job.ID, "err", err)
		return nil, err
	}
	return proof.WithSettledChecks(in.ChangeReport).CurrentChecks(), nil
}

func checkTestPass(cmd string, checks []workercompletion.WorkerInvocationReceipt, err error) string {
	if strings.TrimSpace(cmd) == "" {
		return detailTargetEmpty
	}
	if err != nil {
		return detailRunUnreadable
	}
	passed := false
	for _, check := range checks {
		if !commandsurface.SameCommandLine(check.Command, cmd) {
			continue
		}
		switch check.Verdict {
		case api.SourceVerdictFailed:
			return detailRunFailed
		case api.SourceVerdictPassed:
			passed = true
		default:
			return detailRunMissing
		}
	}
	if passed {
		return ""
	}
	return detailRunMissing
}

func collectModifiedPaths(diverged []string, report *api.WorkerChangeReport) []string {
	raw := append([]string(nil), diverged...)
	if report != nil {
		raw = append(raw, report.ChangedPaths...)
		for _, stat := range report.DiffStat {
			raw = append(raw, stat.Path)
		}
	}
	return cleanPaths(raw)
}
