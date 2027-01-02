package worker

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/linediff"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

// promoteConflictMaxFileBytes bounds the text that a conflict compares and
// shows. A larger file that only one side changed still lands where the digest
// of its start version is recorded.
const promoteConflictMaxFileBytes = 2 << 20 // 2 MiB

// PromoteConflict explains why a path needs coordinator reconcile.
type PromoteConflict struct {
	OverlapOverlayIDs []string `json:"overlap_overlay_ids,omitempty"`
	Path              string   `json:"path"`
	Reason            string   `json:"reason"`
	Base              string   `json:"base,omitempty"`
	Primary           string   `json:"primary,omitempty"`
	Branch            string   `json:"branch,omitempty"`
	Hunks             []api.WorkerMergeHunk
	// why holds every cause; the pack words them when the conflict is shown.
	why []conflictWhy
	// baseUnknown means Base is empty because no base is known.
	baseUnknown bool
	// entryOnly means that a side is no regular file and only the project's can stay.
	entryOnly bool
}

// baseDelta is what the worker changed since the base, or nothing when no base
// is known: against an empty one the whole file would look added.
func (c PromoteConflict) baseDelta() string {
	if c.baseUnknown {
		return ""
	}
	return BranchDelta(c.Base, c.Branch)
}

// projectDelta is what the project changed since the same base.
func (c PromoteConflict) projectDelta() string {
	if c.baseUnknown {
		return ""
	}
	return BranchDelta(c.Base, c.Primary)
}

// PromoteMergeResult is the exact content one path gets without a conflict.
type PromoteMergeResult struct {
	Path    string
	Content checkpoint.Content
}

type promotePrimarySnapshot struct {
	attrs      map[string][]byte
	id, parent string
	content    checkpoint.Content
	exists     bool
	mode       os.FileMode
	// unread means the file could not be read, so the other fields say nothing.
	unread bool
}

// PromoteAssessment classifies every path as clean or conflicting.
type PromoteAssessment struct {
	UnknownOverlap    *api.WorkerUnknownOverlap `json:"unknown_overlap,omitempty"`
	overlaps          map[string][]string
	Conflicts         []PromoteConflict `json:"conflicts,omitempty"`
	CleanPaths        []string          `json:"clean_paths,omitempty"`
	DeletedPaths      []string          `json:"deleted_paths,omitempty"`
	MergeResults      []PromoteMergeResult
	checkpointID      string
	checkpointPreview *checkpoint.PromotionPreview
	bound             *boundCheckpointPlan
	primary           map[string]promotePrimarySnapshot
	live              map[string]*liveLanding
}

func fillMergeResult(ctx context.Context, out *api.WorkerMergeResult, assessment PromoteAssessment, opts promoteOutputOpts) error {
	if out == nil {
		return nil
	}
	out.CleanPaths = append([]string(nil), assessment.CleanPaths...)
	why := make([][]string, len(assessment.Conflicts))
	for i, c := range assessment.Conflicts {
		text, err := c.whyText(ctx)
		if err != nil {
			return err
		}
		why[i] = text
		out.Conflicts = append(out.Conflicts, projectConflictForOutput(c, opts.Detail, text))
	}
	out.PathStatus = buildPathStatus(assessment, out.Applied, opts.Dropped)
	if normalizePromoteDetail(opts.Detail) == PromoteDetailFull {
		out.PathDeltas = assessment.pathDeltas()
	}
	ready, err := buildReadyResolutions(ctx, assessment)
	if err != nil {
		return err
	}
	out.ReadyResolutions = ready
	out.OverlapOverlayIDs = assessment.overlapHandles()
	out.UnknownOverlap = assessment.UnknownOverlap
	if len(assessment.Conflicts) > 0 {
		out.ConflictDigest = buildConflictDigest(assessment.Conflicts, why)
	}
	return nil
}

func buildConflictDigest(conflicts []PromoteConflict, why [][]string) []api.WorkerPromoteConflictDigest {
	if len(conflicts) == 0 {
		return nil
	}
	out := make([]api.WorkerPromoteConflictDigest, 0, len(conflicts))
	for i, c := range conflicts {
		tier := ClassifyConflictTier(c)
		branchDelta := BranchDelta(c.Primary, c.Branch)
		out = append(out, tooloutput.BuildConflictDigestRow(
			c.Path,
			digestSummaryForConflict(c, tier, why[i]),
			c.Hunks,
			shortenDeltaForInline(branchDelta),
			shortenDeltaForInline(c.baseDelta()),
			tier,
		))
	}
	return out
}

// Causes that only the comparison of the versions' text and entries finds.
const (
	CauseBaseTooLarge      checkpoint.ConflictCause = "base_too_large"
	CauseSideUnreadable    checkpoint.ConflictCause = "side_unreadable"
	CauseSideTooLarge      checkpoint.ConflictCause = "side_too_large"
	CauseSideNotText       checkpoint.ConflictCause = "side_not_text"
	CauseSideEncoding      checkpoint.ConflictCause = "side_encoding"
	CauseFolderUnknown     checkpoint.ConflictCause = "folder_unknown"
	CauseNotRegular        checkpoint.ConflictCause = "not_regular"
	CauseProjectFolderOnly checkpoint.ConflictCause = "project_folder_only"
	CauseFolderPermissions checkpoint.ConflictCause = "folder_permissions"
)

type conflictSide string

const (
	sideBase          conflictSide = "base"
	sideProject       conflictSide = "project"
	sideWorker        conflictSide = "worker"
	sideHostStorage   conflictSide = "host_storage"
	sideProtectedPath conflictSide = "protected_path"
)

// conflictWhy is one cause of a conflict with the facts that its sentence names.
type conflictWhy struct {
	Cause    checkpoint.ConflictCause
	Side     conflictSide
	Other    string
	Encoding string
}

// mergeSides are the versions that a landing compares: the base, then the two that changed it.
var mergeSides = []conflictSide{sideBase, sideProject, sideWorker}

// declaredCauses are the causes that have a sentence, with the sides that each can name.
var declaredCauses = map[checkpoint.ConflictCause][]conflictSide{
	checkpoint.CauseBothChanged:        {""},
	checkpoint.CauseEditsOverlap:       {""},
	checkpoint.CauseAttributesOverlap:  {""},
	checkpoint.CauseLinkedFilesDiffer:  {""},
	checkpoint.CauseWorkerDeleted:      {""},
	checkpoint.CauseProjectDeleted:     {""},
	checkpoint.CauseBothAdded:          {""},
	checkpoint.CauseNoBase:             {""},
	checkpoint.CauseSeveralBases:       {""},
	checkpoint.CauseBaseUnreadable:     {""},
	checkpoint.CauseBaseDamaged:        {""},
	checkpoint.CauseUnsupportedKind:    {""},
	checkpoint.CauseReplacedFolderGone: {""},
	checkpoint.CauseWorkerFolderOnly:   {""},
	checkpoint.CauseProjectNotFile:     {""},
	checkpoint.CauseLinkPlaceChanged:   {""},
	checkpoint.CauseNotPermitted:       {"", sideHostStorage, sideProtectedPath},
	checkpoint.CauseFolderHoldsMore:    {""},
	checkpoint.CauseSamePlace:          {""},
	checkpoint.CauseSamePlaceKept:      {""},
	checkpoint.CauseTakesFolder:        {""},
	checkpoint.CauseInTakenFolder:      {""},
	checkpoint.CauseTakesKeptFolder:    {""},
	checkpoint.CauseInAbsentFolder:     {""},
	checkpoint.CauseInNoFolder:         {""},
	CauseBaseTooLarge:                  slices.Concat([]conflictSide{""}, mergeSides[1:]),
	CauseFolderUnknown:                 {""},
	CauseNotRegular:                    {""},
	CauseProjectFolderOnly:             {""},
	CauseFolderPermissions:             {""},
	CauseSideUnreadable:                slices.Concat([]conflictSide{""}, mergeSides),
	CauseSideTooLarge:                  mergeSides,
	CauseSideNotText:                   mergeSides,
	CauseSideEncoding:                  mergeSides,
}

// ConflictCauseFacts are the facts of every declared cause, as its sentence gets them.
func ConflictCauseFacts(other, encoding string) []map[string]any {
	var out []map[string]any
	for _, cause := range slices.Sorted(maps.Keys(declaredCauses)) {
		for _, side := range declaredCauses[cause] {
			out = append(out, conflictWhy{Cause: cause, Side: side, Other: other, Encoding: encoding}.facts())
		}
	}
	return out
}

func (why conflictWhy) facts() map[string]any {
	return map[string]any{
		"cause": string(why.Cause), "side": string(why.Side), "other": why.Other, "encoding": why.Encoding,
		"limit_mib": promoteConflictMaxFileBytes >> 20,
	}
}

func (why conflictWhy) text(ctx context.Context) (string, error) {
	if !slices.Contains(declaredCauses[why.Cause], why.Side) {
		return "", fmt.Errorf("conflict cause %q is not declared with side %q", why.Cause, why.Side)
	}
	text, err := guidance.RenderGuidance(ctx, "enrich/overlay-conflict-cause", why.facts())
	if err != nil {
		return "", fmt.Errorf("render conflict cause %s: %w", why.Cause, err)
	}
	return strings.TrimSpace(text), nil
}

func (c PromoteConflict) whyText(ctx context.Context) ([]string, error) {
	out := make([]string, 0, len(c.why))
	for _, why := range c.why {
		text, err := why.text(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, text)
	}
	return out, nil
}

// sideVersion is one version of a file as far as it was read.
type sideVersion struct {
	body         []byte
	exists, read bool
	// dropped means that it is too large to hold.
	dropped bool
}

func versionOf(content checkpoint.Content) sideVersion {
	return sideVersion{body: content.Body, exists: true, read: !content.Large, dropped: content.Large}
}

// show gives a conflict the text of its versions. When one has no text to show, it names that one
// and shows none, so that no version looks like an empty file.
func (c *PromoteConflict) show(base, project, worker sideVersion) {
	var unread, tooLarge, opaque, encoded []conflictWhy
	text := func(side conflictSide, version sideVersion) string {
		switch {
		case !version.exists:
		case version.dropped || len(version.body) > promoteConflictMaxFileBytes:
			tooLarge = append(tooLarge, conflictWhy{Cause: CauseSideTooLarge, Side: side})
		case !version.read:
			unread = append(unread, conflictWhy{Cause: CauseSideUnreadable, Side: side})
		default:
			value, detection, err := textfile.Decode(version.body, textfile.LimitsForRaw(promoteConflictMaxFileBytes))
			if err != nil {
				opaque = append(opaque, conflictWhy{Cause: CauseSideNotText, Side: side})
				return ""
			}
			if len(version.body) > 0 {
				encoded = append(encoded, conflictWhy{Cause: CauseSideEncoding, Side: side, Encoding: detection.Encoding})
			}
			return value
		}
		return ""
	}
	c.Primary, c.Branch, c.Base = text(sideProject, project), text(sideWorker, worker), text(sideBase, base)
	shared := c.Reason == api.WorkerPromoteReasonSharedTarget
	if slices.ContainsFunc(encoded, func(why conflictWhy) bool { return why.Encoding != encoded[0].Encoding }) {
		if !shared {
			c.Reason = api.WorkerPromoteReasonEncodingChanged
		}
		c.why = append(c.why, encoded...)
	}
	hidden := slices.Concat(unread, tooLarge, opaque)
	c.why = append(c.why, hidden...)
	switch {
	case shared:
	case len(unread) > 0:
		c.Reason = api.WorkerPromoteReasonUnreadable
	case len(opaque) > 0:
		c.Reason = api.WorkerPromoteReasonArtifact
	}
	if len(hidden) > 0 {
		c.Base, c.Primary, c.Branch = "", "", ""
	}
}

func conflictSectionsToHunks(sections []checkpoint.ConflictSection) []api.WorkerMergeHunk {
	if len(sections) == 0 {
		return nil
	}
	hunks := make([]api.WorkerMergeHunk, len(sections))
	for i, s := range sections {
		hunks[i] = api.WorkerMergeHunk{
			StartLine: s.StartLine,
			EndLine:   s.EndLine,
			Base:      s.Base,
			Primary:   s.Target,
			Branch:    s.Worker,
		}
	}
	return hunks
}

func splitDeltaLines(s string) []string {
	if s == "" {
		return nil
	}
	normalized := strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	parts := strings.Split(normalized, "\n")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

const (
	promoteBranchDeltaMaxBytes = 4096
	promoteBranchDeltaTooLarge = "change too large to list line by line"
)

// BranchDelta renders a primary→branch line diff using linediff, bounded to
// promoteBranchDeltaMaxBytes on a whole-character boundary.
func BranchDelta(primary, branch string) string {
	if primary == branch {
		return ""
	}
	pLines := splitDeltaLines(primary)
	bLines := splitDeltaLines(branch)
	ops, err := linediff.Script(pLines, bLines, nil, linediff.MaxCells)
	if err != nil {
		return promoteBranchDeltaTooLarge
	}
	var out strings.Builder
	truncated := false
	for _, op := range ops {
		switch op.Tag {
		case '-':
			if out.Len() > promoteBranchDeltaMaxBytes {
				truncated = true
				break
			}
			out.WriteString("- " + pLines[op.Old] + "\n")
		case '+':
			if out.Len() > promoteBranchDeltaMaxBytes {
				truncated = true
				break
			}
			out.WriteString("+ " + bLines[op.New] + "\n")
		default:
			continue
		}
		if truncated {
			break
		}
	}
	raw := strings.TrimSpace(out.String())
	if truncated || len(raw) > promoteBranchDeltaMaxBytes {
		return runeclamp.FitMarkedBytes(raw+"\n…", promoteBranchDeltaMaxBytes, "\n…")
	}
	return raw
}

func buildConflictSummary(c PromoteConflict) []string {
	var out []string
	maxLines := tooloutput.MaxInlineConflictSummaryLines
	for i, h := range c.Hunks {
		if i >= maxLines {
			out = append(out, "…")
			break
		}
		if line := formatHunkSummaryLine(h); line != "" {
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		if delta := strings.TrimSpace(BranchDelta(c.Primary, c.Branch)); delta != "" {
			for i, line := range strings.Split(delta, "\n") {
				if i >= maxLines-1 {
					out = append(out, "…")
					break
				}
				line = strings.TrimSpace(line)
				if line != "" {
					out = append(out, line)
				}
			}
		}
	}
	return out
}

func formatHunkSummaryLine(h api.WorkerMergeHunk) string {
	end := h.EndLine
	if end <= 0 {
		end = h.StartLine
	}
	rangeLabel := fmt.Sprintf("L%d", h.StartLine)
	if end > h.StartLine {
		rangeLabel = fmt.Sprintf("L%d-%d", h.StartLine, end)
	}
	var parts []string
	if line := strings.TrimSpace(h.Primary); line != "" {
		parts = append(parts, "primary: "+truncateConflictLine(line))
	}
	if line := strings.TrimSpace(h.Branch); line != "" {
		parts = append(parts, "branch: "+truncateConflictLine(line))
	}
	if len(parts) == 0 {
		return rangeLabel
	}
	return rangeLabel + ": " + strings.Join(parts, " | ")
}

func truncateConflictLine(s string) string {
	const maxBytes = 120
	return runeclamp.FitBytes(strings.TrimSpace(s), maxBytes)
}
