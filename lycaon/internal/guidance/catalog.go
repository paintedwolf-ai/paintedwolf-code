package guidance

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolreach"
)

const (
	UtilityPickSeedsSystemRef       = "utility/pick-seeds-system"
	UtilityPickSeedsUserRef         = "utility/pick-seeds-user"
	UtilityRationaleSystemRef       = "utility/rationale-system"
	UtilityRationaleUserRef         = "utility/rationale-user"
	UtilityActivityChangeSystemRef  = "utility/activity-change-system"
	UtilityActivityChangeUserRef    = "utility/activity-change-user"
	UtilityWorkerResultSystemRef    = "utility/worker-result-system"
	UtilityWorkerResultUserRef      = "utility/worker-result-user"
	UtilityStepChangeSystemRef      = "utility/step-change-system"
	UtilityStepChangeUserRef        = "utility/step-change-user"
	UtilityVerifyDetectSystemRef    = "utility/verify-detect-system"
	UtilityCommitMessageSystemRef   = "utility/commit-message-system"
	UtilitySessionTitleSystemRef    = "utility/session-title-system"
	UtilityProjectNameSystemRef     = "utility/project-name-system"
	UtilityTodayLineRef             = "utility/today-line"
	UtilityCommandOutputOmittedRef  = "utility/command-output-omitted"
	UtilityWorkerReportNotKeptRef   = "utility/worker-report-not-kept"
	UtilityWorkerReportShortenedRef = "utility/worker-report-shortened"
	UtilityWorkerReportCheckRef     = "utility/worker-report-check"

	// UtilityBackgroundOutputUncheckedRef ends output whose screening stopped at a limit.
	UtilityBackgroundOutputUncheckedRef = "utility/background-output-unchecked"
)

// CommandOutputOmission states what a command result leaves out of a saved stream.
type CommandOutputOmission struct {
	// Lines counts the lines of which nothing is shown.
	Lines int
	Bytes int64
	// CutLines numbers the lines shown in part, at most the one the start
	// breaks off in and the one the end begins in.
	CutLines   []int
	OutputPath string
	// Complete is false when the capture ended before the stream did, and
	// Unchecked is true when that was because its screening reached a limit. Cut
	// is true when the program wrote more than the capture holds.
	Complete, Unchecked, Cut bool
	TotalLines               int
	TotalBytes               int64
	// NextLine to EndLine are lines to read next of which nothing is shown, if
	// there are any. Where a line is cut, ReadBytes from NextByte are. Both count
	// from 1; a NextLine of zero means that everything saved is shown.
	NextLine, EndLine   int
	NextByte, ReadBytes int64
	// ReadCommand reads a message the omission cuts; empty when it cuts none.
	ReadCommand string
}

// RenderCommandOutputOmitted renders the bounded command output notice against the turn's frozen reach.
func RenderCommandOutputOmitted(ctx context.Context, reach toolreach.Request, omission CommandOutputOmission) (string, error) {
	data := map[string]any{
		"omitted_lines":      withThousands(int64(omission.Lines)),
		"omitted_size":       withThousands(omission.Bytes) + " bytes",
		"cut_lines":          omission.CutLines,
		"only_cut_lines":     omission.Lines == 0 && len(omission.CutLines) > 0,
		"complete":           omission.Complete,
		"unchecked":          omission.Unchecked,
		"cut":                omission.Cut,
		"total_lines":        omission.TotalLines,
		"total_bytes":        omission.TotalBytes,
		"output_path":        omission.OutputPath,
		"quoted_output_path": toolreach.QuotePath(omission.OutputPath, nil),
		"next_line":          omission.NextLine,
		"end_line":           omission.EndLine,
		"next_byte":          omission.NextByte,
		"read_bytes":         omission.ReadBytes,
		"read_command":       omission.ReadCommand,
	}
	block, err := RenderGuidanceWithReach(ctx, reach, UtilityCommandOutputOmittedRef, data)
	if err != nil {
		return "", err
	}
	if block == "" {
		return "", fmt.Errorf("%s rendered no notice", UtilityCommandOutputOmittedRef)
	}
	return block, nil
}

// withThousands writes n with a comma between each group of three digits.
func withThousands(n int64) string {
	digits := strconv.FormatInt(n, 10)
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	return digits
}

// RenderTodayLine renders the date-awareness preamble for lite-model calls.
func RenderTodayLine(ctx context.Context, now time.Time, cutoff string) (string, error) {
	return prompts.RenderUtilityPrompt(ctx, UtilityTodayLineRef, map[string]any{
		"weekday": now.Format("Monday"),
		"date":    now.Format("2006-01-02"),
		"cutoff":  strings.TrimSpace(cutoff),
	})
}
