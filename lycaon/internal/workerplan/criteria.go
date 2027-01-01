package workerplan

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/db"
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
	detailFileUnreadable  = "file_unreadable"
	detailRunFailed       = "run_failed"
	detailRunMissing      = "run_missing"
	detailRunUnreadable   = "run_unreadable"
	detailTargetEmpty     = "target_empty"
)

// DeliveryInput is what a round delivered, for criteria evaluation.
type DeliveryInput struct {
	Worker      workerrecords.Worker
	Job         *api.WorkerTask
	JobComplete bool
	Summary     string
	CheckError  error
	// ChangeReport is the stored report. Closeout has nothing else to go by, so
	// delivery uses nothing else either.
	ChangeReport *api.WorkerChangeReport
	// ResultUnread says that the stored result could not be read, so that the
	// missing report does not mean that nothing changed.
	ResultUnread bool
	Recorded     []workerrecords.CriterionOutcome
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
	changed := reportedPaths(in.ChangeReport)
	recorded := make(map[string]workerrecords.CriterionOutcome, len(in.Recorded))
	for _, previous := range in.Recorded {
		recorded[previous.Criterion] = previous
	}
	var checks []workercompletion.WorkerInvocationReceipt
	var checkErr error
	loaded := false
	files := roundFiles{in: in, changed: changed}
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
			previous, ok := recorded[criterion]
			if !ok {
				continue
			}
			if target, file := strings.CutPrefix(criterion, criterionFileModified); file && previous.Passed {
				dropped, err := s.changeDropped(ctx, target, &files)
				if err != nil {
					return nil, err
				}
				if dropped {
					previous.Passed = false
					previous.Detail, err = s.checkFileModified(ctx, target, &files)
					if err != nil {
						return nil, err
					}
				}
			}
			out = append(out, previous)
			continue
		default:
			var err error
			detail, err = s.evaluateOne(ctx, criterion, &files)
			if err != nil {
				return nil, err
			}
		}
		out = append(out, workerrecords.CriterionOutcome{Criterion: criterion, Passed: detail == "", Detail: detail})
	}
	return out, nil
}

// evaluateOne returns why criterion did not pass, or "" when it passed.
func (s *Service) evaluateOne(ctx context.Context, criterion string, files *roundFiles) (string, error) {
	in := files.in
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
		return s.checkFileModified(ctx, strings.TrimPrefix(criterion, criterionFileModified), files)
	}
	return "", nil
}

// roundFiles holds the paths that a worker changed itself. What else changed in
// the project, or stood in its folder before it began, is no evidence of its work.
type roundFiles struct {
	in      DeliveryInput
	changed []string
	earlier earlierChanges
	read    bool
}

// earlierChanges are the paths of a worker's earlier rounds, apart by whether
// the round's change still stands or was shelved, rejected or undone. unread and
// droppedUnread say that there is such a round whose changes could not be read.
type earlierChanges struct {
	standing      []string
	dropped       []string
	unread        bool
	droppedUnread bool
}

// checkFileModified passes when this round changed target, or an earlier round of
// the same worker did and that change still stands.
func (s *Service) checkFileModified(ctx context.Context, target string, files *roundFiles) (string, error) {
	cleaned := cleanPaths([]string{target})
	if len(cleaned) == 0 {
		return detailTargetEmpty, nil
	}
	covered := func(path string) bool { return pathglob.Covers(cleaned[0], path) }
	if slices.ContainsFunc(files.changed, covered) {
		return "", nil
	}
	if err := s.readEarlier(ctx, files); err != nil {
		return "", err
	}
	if slices.ContainsFunc(files.earlier.standing, covered) {
		return "", nil
	}
	if files.earlier.unread || files.in.ResultUnread || workercompletion.ChangesUnread(files.in.ChangeReport) {
		return detailFileUnreadable, nil
	}
	return detailFileUnmodified, nil
}

// changeDropped reports whether nothing that can be read still shows the worker's
// change of target, and an earlier round that no longer stands made it or may have.
// A rewind or a rejection can come after delivery.
func (s *Service) changeDropped(ctx context.Context, target string, files *roundFiles) (bool, error) {
	cleaned := cleanPaths([]string{target})
	if len(cleaned) == 0 {
		return false, nil
	}
	covered := func(path string) bool { return pathglob.Covers(cleaned[0], path) }
	if slices.ContainsFunc(files.changed, covered) {
		return false, nil
	}
	if err := s.readEarlier(ctx, files); err != nil {
		return false, err
	}
	return !slices.ContainsFunc(files.earlier.standing, covered) &&
		(files.earlier.droppedUnread || slices.ContainsFunc(files.earlier.dropped, covered)), nil
}

func (s *Service) readEarlier(ctx context.Context, files *roundFiles) error {
	if files.read {
		return nil
	}
	earlier, err := s.changesBefore(ctx, files.in)
	if err != nil {
		return err
	}
	files.earlier, files.read = earlier, true
	return nil
}

// changesBefore lists what the worker changed in the rounds before in.Job. A
// survey starts where its round did, so it does not repeat them.
func (s *Service) changesBefore(ctx context.Context, in DeliveryInput) (earlierChanges, error) {
	if in.Job == nil || in.Worker.ID == "" {
		return earlierChanges{}, nil
	}
	actor := coordinator(in.Worker.SessionID)
	rounds, err := s.records.Rounds(ctx, actor, in.Worker.ID)
	if err != nil {
		return earlierChanges{}, err
	}
	current := slices.IndexFunc(rounds, func(r workerrecords.Round) bool { return r.JobID == in.Job.ID })
	if current <= 0 {
		return earlierChanges{}, nil
	}
	dispositions, err := s.records.Dispositions(ctx, actor, in.Worker.ID)
	if err != nil {
		return earlierChanges{}, err
	}
	dropped := make(map[string]bool, len(dispositions))
	for _, d := range dispositions {
		switch d.Current() {
		case workerrecords.ChangeShelved, workerrecords.ChangeRejected, workerrecords.ChangeUndone:
			dropped[d.ResultID] = true
		}
	}
	var out earlierChanges
	for _, round := range rounds[:current] {
		job, _, err := s.jobs.ReadTask(ctx, round.JobID)
		if err != nil && !db.IsDamaged(err) {
			return earlierChanges{}, err
		}
		unread := err != nil || job == nil || job.Result == nil
		var report *api.WorkerChangeReport
		if !unread {
			report = job.Result.ChangeReport
		}
		if dropped[round.ResultID] {
			out.dropped = append(out.dropped, reportedPaths(report)...)
			out.droppedUnread = out.droppedUnread || unread
		} else {
			out.standing = append(out.standing, reportedPaths(report)...)
			out.unread = out.unread || unread || workercompletion.ChangesUnread(report)
		}
	}
	return out, nil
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

func reportedPaths(report *api.WorkerChangeReport) []string {
	if report == nil {
		return nil
	}
	raw := slices.Clone(report.ChangedPaths)
	for _, stat := range report.DiffStat {
		raw = append(raw, stat.Path)
	}
	return cleanPaths(raw)
}
