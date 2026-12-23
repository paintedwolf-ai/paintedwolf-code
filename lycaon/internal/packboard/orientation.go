package packboard

import (
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/pkg/api"
)

// shortIDBytes bounds an id rendered inline on the board.
const shortIDBytes = 4

// PackBoardSentinel marks compact pack-board inject/tool output blocks.
const PackBoardSentinel = "<!-- pack-board:v1 -->"

// OrientOpts controls orientation line assembly.
type OrientOpts struct {
	OmitDelegation    bool
	Now               time.Time
	IncludeDetail     bool
	TruncatedSections *[]string
	ScanBoard         ScanBoardOptions
}

// FormatNowLine returns a local clock line: "Now: YYYY-MM-DD HH:MM TZ".
func FormatNowLine(now time.Time) string {
	local := now.Local()
	tz := local.Format("MST")
	if strings.HasPrefix(tz, "+") || strings.HasPrefix(tz, "-") {
		_, offset := local.Zone()
		tz = formatTZAbbrev(offset)
	}
	return "Now: " + local.Format("2006-01-02 15:04") + " " + tz
}

// OrientationDayKey returns local YYYY-MM-DD for pack_content_hash day boundary.
func OrientationDayKey(now time.Time) string {
	return now.Local().Format("2006-01-02")
}

// BuildOrientationLines assembles pack board orientation lines (no sentinel, no truncation).
func BuildOrientationLines(snapshot api.BoardSnapshot, opts OrientOpts) []string {
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tasks := WorkerTasksFromSnapshot(snapshot)

	var lines []string
	lines = append(lines, FormatNowLine(now))
	if host := FormatHostLine(snapshot.Host); host != "" {
		lines = append(lines, host)
	}
	if toolchains := FormatToolchainsLine(snapshot.Host); toolchains != "" {
		lines = append(lines, toolchains)
	}
	lines = append(lines, RepoOrientationLines(snapshot.Repo)...)
	if git := FormatGitLine(snapshot.Git, snapshot.Repo); git != "" {
		lines = append(lines, git)
	}
	if wt := FormatWorktreeLine(snapshot.Git); wt != "" {
		lines = append(lines, wt)
	}
	if other := FormatOtherReposLine(snapshot.Git); other != "" {
		lines = append(lines, other)
	}
	lines = append(lines, workerStateLinesWithDetail(snapshot, now, opts.IncludeDetail)...)
	if scanLines := FormatScansLinesWithOptions(snapshot.Scans, gitHeadShort(snapshot.Git), now, opts.IncludeDetail, opts.ScanBoard); len(scanLines) > 0 {
		lines = append(lines, scanLines...)
	}
	if flags := FormatFlagsLine(StandingFlagsFromSnapshot(snapshot)); flags != "" {
		lines = append(lines, flags)
	}
	if reserved := FormatReservedPathsLines(ReservationsFromSnapshot(snapshot)); len(reserved) > 0 {
		lines = append(lines, reserved...)
	}
	if opts.IncludeDetail {
		if len(NamedWorkersFromSnapshot(snapshot)) == 0 {
			for _, t := range tasks {
				lines = append(lines, FormatWorkerDetailLine(t, now))
			}
		}
	}
	return lines
}

// TruncateLinesBottomUp drops trailing lines until the joined body fits max.
func TruncateLinesBottomUp(lines []string, max int, truncated *[]string) ([]string, bool) {
	for len(lines) > 0 {
		body := strings.Join(lines, "\n")
		if len(body) <= max {
			return lines, false
		}
		dropped := lines[len(lines)-1]
		lines = lines[:len(lines)-1]
		if truncated != nil {
			*truncated = append(*truncated, dropped)
		}
	}
	return lines, true
}

// FormatOverlayMergePlanLine summarizes the landing order of pending results
// by worker for board orientation.
func FormatOverlayMergePlanLine(plan *api.OverlayMergePlan) string {
	if plan == nil || plan.PendingCount == 0 {
		return ""
	}
	workers := make(map[string]string, len(plan.Entries))
	for _, entry := range plan.Entries {
		workers[entry.OverlayID] = entry.Worker
	}
	names := func(handles []string) []string {
		out := make([]string, 0, len(handles))
		for _, h := range handles {
			if name := workers[h]; name != "" {
				out = append(out, name)
			}
		}
		return out
	}
	line := fmt.Sprintf("Overlay plan: %d pending", plan.PendingCount)
	if order := names(plan.PromoteSequence); len(order) > 1 {
		line += " · land " + strings.Join(order, " → ")
	}
	var shared []string
	for _, row := range plan.SharedPaths {
		if who := names(row.OverlayIDs); len(who) > 1 {
			shared = append(shared, fmt.Sprintf("%s (%s)", row.Path, strings.Join(who, ", ")))
		}
	}
	if len(shared) > 0 {
		line += " · shared " + strings.Join(shared, "; ")
	}
	return line
}

func FormatWorkLine(tasks []api.WorkerTask, now time.Time) string {
	outcomes := CountWorkerOutcomes(tasks)
	inFlight := inFlightWorkerTasks(tasks)
	if len(inFlight) > 0 {
		line := fmt.Sprintf("Work: %d in flight", len(inFlight))
		agents := make([]string, 0, len(inFlight))
		for _, t := range inFlight {
			agent := strings.TrimSpace(t.AgentType)
			if agent == "" {
				agent = "worker"
			}
			agents = append(agents, agent)
		}
		line += " · " + strings.Join(agents, " · ")
		if labels := outcomes.Labels(); len(labels) > 0 {
			line += " · " + strings.Join(labels, " · ")
		}
		oldest := oldestStartedAt(inFlight)
		if oldest != nil {
			if rel := FormatRelativeSince(now, *oldest); rel != "" {
				line += " · " + rel
			}
		}
		return line
	}
	if outcomes.Total() == 0 {
		return ""
	}
	line := "Work: " + strings.Join(outcomes.Labels(), " · ")
	last := latestCompletedAt(tasks)
	if last != nil {
		if rel := FormatRelativeDuration(now, *last); rel != "" {
			line += " · last " + rel
		}
	}
	return line
}

// FormatBranchMergeLine counts write results by merge status for board
// orientation; the worker roster names them.
func FormatBranchMergeLine(tasks []api.WorkerTask) string {
	counts := map[api.WorkerMergeStatus]int{}
	for _, t := range tasks {
		if strings.TrimSpace(t.WorkspaceRoot) == "" && t.MergeStatus == "" {
			continue
		}
		status := t.MergeStatus
		if status == api.WorkerMergeStatusApplying {
			status = api.WorkerMergeStatusPending
		}
		counts[status]++
	}
	var parts []string
	for _, status := range []api.WorkerMergeStatus{api.WorkerMergeStatusPending, api.WorkerMergeStatusRebasing, api.WorkerMergeStatusMerged, api.WorkerMergeStatusOrphaned, api.WorkerMergeStatusRejected} {
		if n := counts[status]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, status))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "Merge: " + strings.Join(parts, " · ")
}

func inFlightWorkerTasks(tasks []api.WorkerTask) []api.WorkerTask {
	var out []api.WorkerTask
	for _, t := range tasks {
		if !t.Status.IsTerminal() {
			out = append(out, t)
		}
	}
	return out
}

// WorkerJobIDPrefix returns a short job id prefix for roster lines (e.g. 8a3f…).
func WorkerJobIDPrefix(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "????"
	}
	return runeclamp.ClampBytes(id, shortIDBytes)
}

// FormatScansLines renders compact inject or full per-kind scan summaries.
func FormatScansLines(scans *api.BoardScansSlice, gitHeadShort string, now time.Time, full bool) []string {
	return FormatScansLinesWithOptions(scans, gitHeadShort, now, full, ScanBoardOptions{})
}

// FormatScansLinesWithOptions renders compact inject or full per-kind scan
// summaries with typed recipient reach and authorized database operand options.
func FormatScansLinesWithOptions(scans *api.BoardScansSlice, gitHeadShort string, now time.Time, full bool, opts ScanBoardOptions) []string {
	if scans == nil || (scans.CurrentAssessment == nil && scans.LatestAttempt == nil) {
		return nil
	}
	if full {
		return FormatScansDetailLines(scans, gitHeadShort, now)
	}
	lines := make([]string, 0, 2)
	if line := FormatScansLineWithOptions(scans.CurrentAssessment, scans.Compare, gitHeadShort, now, opts); line != "" {
		lines = append(lines, line)
	}
	if line := FormatScansLineWithOptions(scans.LatestAttempt, nil, gitHeadShort, now, opts); line != "" {
		lines = append(lines, strings.Replace(line, "Scan:", "Latest scan attempt:", 1))
	}
	return lines
}

// ScanBoardOptions carries typed recipient reach and the authorized database
// operand (already quoted by workspace.QuotedOperand / workspace.Frame.Operand)
// for rendering scan board pointers without hardcoded prose or hand-quoting.
type ScanBoardOptions struct {
	CanReadRootRecords bool
	// RootDBOperand is an authorized shell operand from workspace.QuotedOperand
	// or workspace.Frame.Operand. Alternatively, Namespace + Basename are quoted
	// through workspace.QuotedOperand.
	RootDBOperand string
	Namespace     string
	Basename      string
}

func (o ScanBoardOptions) quotedOperand() string {
	if op := strings.TrimSpace(o.RootDBOperand); op != "" {
		return op
	}
	if ns := strings.TrimSpace(o.Namespace); ns != "" && strings.TrimSpace(o.Basename) != "" {
		return workspace.QuotedOperand(ns, o.Basename)
	}
	return ""
}

// FormatScansLineWithOptions renders a one-line summary of the most recent scan
// using typed recipient reach and authorized database operand options.
func FormatScansLineWithOptions(summary *api.BoardScanSummary, compare *api.BoardScanCompareSlice, gitHeadShort string, now time.Time, opts ScanBoardOptions) string {
	return formatScansLine(summary, compare, gitHeadShort, now, opts)
}

// FormatScansLine renders a one-line summary of the most recent scan.
func FormatScansLine(summary *api.BoardScanSummary, compare *api.BoardScanCompareSlice, gitHeadShort string, now time.Time) string {
	return formatScansLine(summary, compare, gitHeadShort, now, ScanBoardOptions{})
}

func formatScansLine(summary *api.BoardScanSummary, compare *api.BoardScanCompareSlice, gitHeadShort string, now time.Time, opts ScanBoardOptions) string {
	if summary == nil {
		return ""
	}
	s := summary
	parts := []string{"Scan: " + string(s.Status)}
	if id := shortScanBoardID(s.AssessmentID); id != "" {
		parts = append(parts, "assessment "+id)
	}
	if head := strings.TrimSpace(s.HeadShort); head != "" {
		parts = append(parts, "head "+head)
	}
	if cats := scanCategoriesLabel(s.Categories); cats != "" {
		parts = append(parts, cats)
	}
	switch s.Status {
	case api.CodeScanStatusComplete:
		if s.CoverageStatus != "" && s.CoverageStatus != api.ScanCoverageComplete {
			parts = append(parts, "coverage "+string(s.CoverageStatus))
		}
		if s.FindingsCount == 0 && len(s.WarningSummary) == 0 && (s.CoverageStatus == "" || s.CoverageStatus == api.ScanCoverageComplete) {
			parts = append(parts, "clean")
		} else {
			parts = append(parts, fmt.Sprintf("%d findings", s.FindingsCount))
			if tail := formatCompareRegressionTail(compare); tail != "" {
				parts = append(parts, tail)
			}
			if compare != nil {
				if baseline := shortScanBoardID(compare.BaselineAssessmentID); baseline != "" {
					parts = append(parts, "prior assessment "+baseline)
				}
			}
			if tail := formatFindingsLevelTail(s.FindingsByLevel); tail != "" {
				parts = append(parts, tail)
			}
			if top := formatTopLocationsSegment(s.TopLocations, boardTopLocationsInjectCap()); top != "" {
				parts = append(parts, top)
			}
		}
		if warn := formatScanWarningsBoardSegment(s.WarningSummary, s.AssessmentID, opts); warn != "" {
			parts = append(parts, "warn: "+warn)
		}
	case api.CodeScanStatusFailed:
		parts = append(parts, "not clean")
		if msg := truncateScanBoardError(s.Error); msg != "" {
			parts = append(parts, "err: "+msg)
		}
	case api.CodeScanStatusTimedOut:
		parts = append(parts, "timed out")
		if msg := truncateScanBoardError(s.Error); msg != "" {
			parts = append(parts, "err: "+msg)
		}
	case api.CodeScanStatusSuperseded:
		parts = append(parts, "superseded")
	case api.CodeScanStatusCanceled:
		parts = append(parts, "canceled")
	case api.CodeScanStatusPending:
		parts = append(parts, "queued")
	case api.CodeScanStatusRunning:
		if s.LongRunning {
			parts = append(parts, "long-running")
		}
	}
	if gitHeadShort != "" && s.HeadShort != "" && s.HeadShort != gitHeadShort {
		parts = append(parts, "stale vs git")
	}
	when := s.CompletedAt
	if when == nil || when.IsZero() {
		when = s.StartedAt
		if when == nil || when.IsZero() {
			when = &s.CreatedAt
		}
	}
	if !when.IsZero() {
		if s.Status == api.CodeScanStatusRunning || s.Status == api.CodeScanStatusPending {
			if rel := FormatRelativeSince(now, *when); rel != "" {
				parts = append(parts, rel)
			}
		} else {
			if rel := FormatRelativeDuration(now, *when); rel != "" {
				parts = append(parts, rel)
			}
		}
	}
	return strings.Join(parts, " · ")
}

func formatCompareRegressionTail(compare *api.BoardScanCompareSlice) string {
	if compare == nil {
		return ""
	}
	if compare.NewCount > 0 {
		critical := 0
		if compare.NewByLevel != nil {
			critical = compare.NewByLevel[string(api.FindingLevelCritical)]
		}
		if critical > 0 {
			return fmt.Sprintf("regression · +%d critical", critical)
		}
		return fmt.Sprintf("+%d new", compare.NewCount)
	}
	if compare.ResolvedCount > 0 {
		return fmt.Sprintf("−%d resolved", compare.ResolvedCount)
	}
	return ""
}

// FormatScansDetailLines renders multi-line per-kind scan rows for detail_level full.
func FormatScansDetailLines(scans *api.BoardScansSlice, gitHeadShort string, now time.Time) []string {
	if scans == nil || (scans.CurrentAssessment == nil && scans.LatestAttempt == nil) {
		return nil
	}
	if scans.CurrentAssessment == nil {
		line := FormatScansLine(scans.LatestAttempt, nil, gitHeadShort, now)
		if line == "" {
			return nil
		}
		return []string{strings.Replace(line, "Scan:", "Latest scan attempt:", 1)}
	}
	summary := scans.CurrentAssessment
	line := FormatScansLine(summary, scans.Compare, gitHeadShort, now)
	if line == "" {
		return nil
	}
	if summary == nil || summary.Status != api.CodeScanStatusComplete {
		return []string{line}
	}
	byKind := summary.FindingsByKind
	if len(byKind) == 0 {
		return []string{line}
	}
	kinds := []struct {
		label string
		key   string
	}{
		{"SAST", string(api.FindingKindSAST)},
		{"SCA", string(api.FindingKindSCA)},
		{"Secret", string(api.FindingKindSecret)},
	}
	lines := []string{line}
	if attempt := FormatScansLine(scans.LatestAttempt, nil, gitHeadShort, now); attempt != "" {
		lines = append(lines, strings.Replace(attempt, "Scan:", "Latest scan attempt:", 1))
	}
	for i, kind := range kinds {
		count := byKind[kind.key]
		prefix := "├─"
		if i == len(kinds)-1 {
			prefix = "└─"
		}
		segment := fmt.Sprintf("%s %s %d", prefix, kind.label, count)
		if kind.key == string(api.FindingKindSAST) && summary.UnmappedCount > 0 {
			segment += fmt.Sprintf(" · %d unmapped", summary.UnmappedCount)
		}
		if top := formatTopLocationsSegment(summary.TopLocations, 5); top != "" && count > 0 {
			segment += " · " + top
		}
		lines = append(lines, segment)
	}
	if compare := scans.Compare; compare != nil {
		for _, stub := range compare.TopNew {
			if stub.File == "" || stub.RuleID == "" {
				continue
			}
			lines = append(lines, "  "+stub.File+":"+stub.RuleID)
		}
	}
	return lines
}

func gitHeadShort(git *api.BoardGitSlice) string {
	if git == nil {
		return ""
	}
	return strings.TrimSpace(git.HeadShort)
}

func boardTopLocationsInjectCap() int {
	return 3
}

func formatTopLocationsSegment(locs []api.BoardScanTopLocation, limit int) string {
	if limit <= 0 || len(locs) == 0 {
		return ""
	}
	if len(locs) > limit {
		locs = locs[:limit]
	}
	parts := make([]string, 0, len(locs))
	for _, loc := range locs {
		uri := strings.TrimSpace(loc.URI)
		if uri == "" {
			continue
		}
		if loc.StartLine > 0 {
			parts = append(parts, fmt.Sprintf("%s:%d", uri, loc.StartLine))
		} else {
			parts = append(parts, uri)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "top: " + strings.Join(parts, ", ")
}

func formatFindingsLevelTail(byLevel map[string]int) string {
	if len(byLevel) == 0 {
		return ""
	}
	errCount := byLevel[string(api.FindingLevelCritical)] + byLevel[string(api.FindingLevelHigh)]
	warnCount := byLevel[string(api.FindingLevelMedium)]
	parts := make([]string, 0, 2)
	if errCount > 0 {
		parts = append(parts, fmt.Sprintf("%derr", errCount))
	}
	if warnCount > 0 {
		parts = append(parts, fmt.Sprintf("%dwarn", warnCount))
	}
	return strings.Join(parts, " ")
}

// quoteSQLStringLiteral quotes v as a single-quoted SQL string literal,
// rejecting NUL bytes.
func quoteSQLStringLiteral(v string) (string, bool) {
	if strings.ContainsRune(v, '\x00') {
		return "", false
	}
	return "'" + strings.ReplaceAll(v, "'", "''") + "'", true
}

// quoteShellSingle quotes a SQL statement as a single-quoted POSIX shell word
// so metacharacters inside literals never expand.
func quoteShellSingle(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ScanCoverageQuery returns the host-supplied sqlite3 command over scan_coverage
// using an authorized database operand from workspace.QuotedOperand and proper
// SQL + shell quoting. Returns empty when the operand or identifier is invalid.
func ScanCoverageQuery(quotedRootOperand, passID string) string {
	quotedRootOperand = strings.TrimSpace(quotedRootOperand)
	passID = strings.TrimSpace(passID)
	if quotedRootOperand == "" || strings.ContainsRune(quotedRootOperand, '\x00') {
		return ""
	}
	var sqlText string
	if passID != "" {
		lit, ok := quoteSQLStringLiteral(passID)
		if !ok {
			return ""
		}
		sqlText = "SELECT c.scan_id, c.scanner, c.warning_kind, c.path, c.line, c.construct, c.detail FROM scan_coverage c JOIN scan_runs r ON r.scan_id = c.scan_id WHERE r.pass_id = " + lit
	} else {
		sqlText = "SELECT scan_id, scanner, warning_kind, path, line, construct, detail FROM scan_coverage"
	}
	return "sqlite3 " + quotedRootOperand + " " + quoteShellSingle(sqlText)
}

// ScanLimitationCount returns the total count of analysis limitations in summaries.
func ScanLimitationCount(summaries []api.ScanWarningSummary) int {
	count := 0
	for _, summary := range summaries {
		count += summary.Count
	}
	return count
}

func formatScanWarningsBoardSegment(summaries []api.ScanWarningSummary, passID string, opts ScanBoardOptions) string {
	count := ScanLimitationCount(summaries)
	if count == 0 {
		return ""
	}
	label := fmt.Sprintf("%d analysis limitations", count)
	if count == 1 {
		label = "1 analysis limitation"
	}
	if opts.CanReadRootRecords {
		if q := ScanCoverageQuery(opts.quotedOperand(), passID); q != "" {
			return label + "; " + q
		}
	}
	return label
}

func shortScanBoardID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) >= 8 {
		return id[:8]
	}
	return id
}

func scanCategoriesLabel(cats []api.ScanCategory) string {
	if len(cats) == 0 {
		return ""
	}
	out := make([]string, 0, len(cats))
	for _, c := range cats {
		s := strings.TrimSpace(string(c))
		if s != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, ",")
}

// Unknown workspaces retain the inspection suggestion.
const GitNoneOrientationLine = "Git: none · verify with command"

// Measured empty workspaces omit the inspection suggestion.
const GitNoneEmptyRepoOrientationLine = "Git: none"

// RepoEmptyOrientationLine applies only to measured empty workspaces.
const RepoEmptyOrientationLine = "Repo: empty · no files yet · skip read scouts"

// RepoKnownEmpty requires a settled, exhaustive measurement.
func RepoKnownEmpty(repo api.RepoBrief) bool {
	return !repo.Refreshing && !repo.Incomplete && !repo.GeneratedAt.IsZero() && repo.FileCount == 0 && len(repo.Languages) == 0
}

// RepoOrientationLines renders repo + layout orientation lines for a brief.
func RepoOrientationLines(repo api.RepoBrief) []string {
	repoLine := FormatRepoLine(repo)
	if repoLine == "" {
		return nil
	}
	out := []string{repoLine}
	if layout := FormatLayoutLine(repo); layout != "" {
		out = append(out, layout)
	}
	return out
}

// FormatRepoLine distinguishes measured emptiness from incomplete inventory.
func FormatRepoLine(repo api.RepoBrief) string {
	if repo.FileCount == 0 && len(repo.Languages) == 0 {
		if RepoKnownEmpty(repo) {
			return RepoEmptyOrientationLine
		}
		if repo.Incomplete {
			return "Repo: file inventory incomplete"
		}
		return ""
	}
	line := fmt.Sprintf("Repo: %d files", repo.FileCount)
	if repo.Incomplete {
		line = fmt.Sprintf("Repo: %d observed files", repo.FileCount)
	}
	if len(repo.Languages) > 0 {
		line += " · " + strings.Join(repo.Languages, "+")
	}
	if repo.Refreshing {
		line += " · refreshing"
	} else if repo.Incomplete {
		line += " · incomplete coverage"
	}
	return line
}

func FormatGitLine(git *api.BoardGitSlice, repo api.RepoBrief) string {
	if git == nil {
		return ""
	}
	if !git.Available {
		if RepoKnownEmpty(repo) {
			return GitNoneEmptyRepoOrientationLine
		}
		return GitNoneOrientationLine
	}
	if strings.TrimSpace(git.Branch) == "" {
		return ""
	}
	if git.Dirty {
		n := git.StagedCount + git.UnstagedCount
		return fmt.Sprintf("Git: %s · dirty (%d)", git.Branch, n)
	}
	return "Git: " + git.Branch + " · clean"
}

// Unbound sessions omit the worktree line.
func FormatWorktreeLine(git *api.BoardGitSlice) string {
	if git == nil || git.Worktree == nil {
		return ""
	}
	wt := git.Worktree
	branch := strings.TrimSpace(wt.Branch)
	base := strings.TrimSpace(wt.BaseBranch)
	if branch == "" || base == "" {
		return ""
	}
	line := fmt.Sprintf("Worktree: %s from %s · %d ahead", branch, base, wt.AheadOfBase)
	if wt.BehindBase > 0 {
		line += fmt.Sprintf(" · %d behind", wt.BehindBase)
	}
	if wt.Dirty {
		line += " · uncommitted"
	}
	return line
}

// FormatOtherReposLine includes only dirty, non-active repositories.
func FormatOtherReposLine(git *api.BoardGitSlice) string {
	if git == nil || len(git.Others) == 0 {
		return ""
	}
	segs := make([]string, 0, len(git.Others))
	for _, o := range git.Others {
		if !o.Dirty {
			continue
		}
		n := o.StagedCount + o.UnstagedCount
		label := strings.TrimSpace(o.Label)
		branch := strings.TrimSpace(o.Branch)
		segs = append(segs, fmt.Sprintf("%s %s · dirty (%d)", label, branch, n))
	}
	if len(segs) == 0 {
		return ""
	}
	line := "Other repos: " + strings.Join(segs, " · ")
	if git.OthersTruncated > 0 {
		line += fmt.Sprintf(" · +%d more", git.OthersTruncated)
	}
	return line
}

func FormatWorkerDetailLine(t api.WorkerTask, now time.Time) string {
	agent := strings.TrimSpace(t.AgentType)
	if agent == "" {
		agent = "worker"
	}
	line := "Task: " + agent + " · " + string(t.Status)
	if t.StartedAt != nil {
		line += " · " + FormatRelativeSince(now, *t.StartedAt)
	}
	line += formatWorkerRoundSegment(t)
	return line
}

// formatWorkerRoundSegment reports how many model turns the worker's job has taken.
func formatWorkerRoundSegment(t api.WorkerTask) string {
	if t.ToolLoopsUsed <= 0 {
		return ""
	}
	return fmt.Sprintf(" · %d turns", t.ToolLoopsUsed)
}

func oldestStartedAt(tasks []api.WorkerTask) *time.Time {
	var best *time.Time
	for _, t := range tasks {
		if t.StartedAt == nil {
			continue
		}
		if best == nil || t.StartedAt.Before(*best) {
			ts := t.StartedAt.UTC()
			best = &ts
		}
	}
	return best
}

func latestCompletedAt(tasks []api.WorkerTask) *time.Time {
	var best *time.Time
	for _, t := range tasks {
		if t.CompletedAt == nil {
			continue
		}
		if best == nil || t.CompletedAt.After(*best) {
			ts := t.CompletedAt.UTC()
			best = &ts
		}
	}
	return best
}

func formatTZAbbrev(offsetSec int) string {
	if offsetSec == 0 {
		return "UTC"
	}
	hours := offsetSec / 3600
	if hours == 0 {
		return "UTC"
	}
	if hours > 0 {
		return "UTC+" + itoa(hours)
	}
	return "UTC" + itoa(hours)
}

func itoa(n int) string {
	if n < 0 {
		return "-" + itoa(-n)
	}
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
