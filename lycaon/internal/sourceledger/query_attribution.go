package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/pkg/api"
)

type AttributionInterval struct {
	StartLine, EndLine int
	Origin             api.SourceChangeOrigin
	ActorLabel         string
	PersonID           string
	SessionID          string
	JobID              string
	Turn               int
	ToolCallID         string
	TS                 time.Time
	EffectID           string
}

// PresentFiles lists the recorded files of one root that exist, in path order.
func (s *History) PresentFiles(ctx context.Context, projectID string, branch sourcebranch.ID, rootID string) ([]string, error) {
	if s == nil {
		return nil, nil
	}
	return s.queries.ListSourcePresentFiles(ctx, db.ListSourcePresentFilesParams{ProjectID: projectID, BranchID: branch.String(), RootID: rootID})
}

type AttributionResult struct {
	FileID     string
	VersionID  string
	HeadSHA256 string
	Intervals  []AttributionInterval
}

// VersionAttribution returns the authors of one version's lines. It reports
// false when they are not recorded: line authors follow the head of a branch,
// and an older version has its own only where its text identities were saved.
func (s *History) VersionAttribution(ctx context.Context, projectID, versionID string) (AttributionResult, bool, error) {
	if s == nil || projectID == "" || versionID == "" {
		return AttributionResult{}, false, nil
	}
	version, err := s.queries.GetSourceVersion(ctx, versionID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && version.ProjectID != projectID {
		return AttributionResult{}, false, nil
	}
	if err != nil {
		return AttributionResult{}, false, err
	}
	head, err := s.queries.GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{
		ProjectID: projectID, BranchID: version.BranchID, RootID: version.RootID, Path: version.Path,
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return AttributionResult{}, false, err
	}
	if err == nil && head.VersionID == versionID {
		out, err := s.QueryAttribution(ctx, projectID, sourcebranch.ID(version.BranchID), version.RootID, version.Path)
		return out, err == nil, err
	}
	state, err := s.comparisons.versionTextState(ctx, versionID)
	if err != nil || state == nil {
		return AttributionResult{}, false, err
	}
	out, err := s.comparisons.savedTextAttribution(ctx, projectID, versionID, AttributionResult{FileID: version.FileID, VersionID: versionID, HeadSHA256: version.ContentSha256})
	return out, err == nil, err
}

func (s *History) QueryAttribution(
	ctx context.Context,
	projectID string, branch sourcebranch.ID, rootID, path string,
) (AttributionResult, error) {
	out := AttributionResult{Intervals: []AttributionInterval{}}
	if s == nil || projectID == "" || rootID == "" || path == "" {
		return out, nil
	}
	head, err := s.queries.GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{
		ProjectID: projectID, BranchID: branch.String(), RootID: rootID, Path: path,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.FileID, out.VersionID, out.HeadSHA256 = head.FileID, head.VersionID, head.ContentSha256
	attrs, err := s.queries.ListSourceLineAttrForFile(ctx, db.ListSourceLineAttrForFileParams{
		ProjectID: projectID, BranchID: branch.String(), FileID: head.FileID,
	})
	if err != nil {
		return out, err
	}
	operations := make(map[string]db.GetSourceOperationRow)
	for _, attr := range attrs {
		effect, effectErr := s.queries.GetSourceEffect(ctx, attr.EffectID)
		if errors.Is(effectErr, sql.ErrNoRows) {
			continue
		}
		if effectErr != nil {
			return out, effectErr
		}
		operation, ok := operations[effect.OperationID]
		if !ok {
			operation, effectErr = s.queries.GetSourceOperation(ctx, effect.OperationID)
			if effectErr != nil {
				return out, effectErr
			}
			operations[effect.OperationID] = operation
		}
		ts, _ := time.Parse(time.RFC3339Nano, effect.CreatedTs)
		out.Intervals = append(out.Intervals, AttributionInterval{
			StartLine: int(attr.StartLine), EndLine: int(attr.EndLine),
			Origin:     api.SourceChangeOrigin(operation.Origin),
			ActorLabel: operation.ActorLabel,
			PersonID:   operation.PersonID.String,
			SessionID:  operation.SessionID, JobID: operation.JobID, Turn: int(operation.Turn),
			ToolCallID: operation.ToolCallID, TS: ts, EffectID: effect.ID,
		})
	}
	return s.comparisons.savedTextAttribution(ctx, projectID, head.VersionID, out)
}
