package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	return s.queryAttributionSnapshot(ctx, projectID, "", "", "", versionID)
}

// QueryAttribution returns the authors of the head version's lines at
// (projectID, branch, rootID, path) from a single read snapshot.
func (s *History) QueryAttribution(
	ctx context.Context,
	projectID string, branch sourcebranch.ID, rootID, path string,
) (AttributionResult, error) {
	if s == nil || projectID == "" || rootID == "" || path == "" {
		return AttributionResult{Intervals: []AttributionInterval{}}, nil
	}
	out, _, err := s.queryAttributionSnapshot(ctx, projectID, branch, rootID, path, "")
	return out, err
}

// queryAttributionSnapshot reads head, line attribution intervals, their
// effects/operations, and saved text attribution within one read snapshot so
// text version and authors always agree. When wantVersionID is non-empty and
// no longer the branch head in this snapshot, only saved text attribution
// counts; otherwise known is false.
func (s *History) queryAttributionSnapshot(
	ctx context.Context,
	projectID string,
	branch sourcebranch.ID,
	rootID, path, wantVersionID string,
) (AttributionResult, bool, error) {
	empty := AttributionResult{Intervals: []AttributionInterval{}}
	if s.sqlDB == nil {
		return empty, false, fmt.Errorf("ledger not configured")
	}
	tx, err := db.BeginReadSnapshot(ctx, s.sqlDB)
	if err != nil {
		return empty, false, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	comp := s.comparisons
	if comp != nil {
		comp = comp.withTx(tx)
	}

	var version db.GetSourceVersionRow
	if wantVersionID != "" {
		var err error
		version, err = q.GetSourceVersion(ctx, wantVersionID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && version.ProjectID != projectID) {
			return AttributionResult{}, false, nil
		}
		if err != nil {
			return AttributionResult{}, false, err
		}
		branch = sourcebranch.ID(version.BranchID)
		rootID = version.RootID
		path = version.Path
	}

	head, err := q.GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{
		ProjectID: projectID, BranchID: branch.String(), RootID: rootID, Path: path,
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return empty, false, err
	}
	headFound := err == nil

	if wantVersionID != "" && (!headFound || head.VersionID != wantVersionID) {
		if comp == nil {
			return AttributionResult{}, false, nil
		}
		state, stateErr := comp.versionTextState(ctx, wantVersionID)
		if stateErr != nil || state == nil {
			return AttributionResult{}, false, stateErr
		}
		out, savedErr := comp.savedTextAttribution(ctx, projectID, wantVersionID, AttributionResult{
			FileID: version.FileID, VersionID: wantVersionID, HeadSHA256: version.ContentSha256,
		})
		return out, savedErr == nil, savedErr
	}
	if !headFound {
		return empty, false, nil
	}

	if s.readSnapshotHook != nil {
		s.readSnapshotHook("after_head")
	}

	out := AttributionResult{
		FileID:     head.FileID,
		VersionID:  head.VersionID,
		HeadSHA256: head.ContentSha256,
		Intervals:  []AttributionInterval{},
	}
	attrs, err := q.ListSourceLineAttrForFile(ctx, db.ListSourceLineAttrForFileParams{
		ProjectID: projectID, BranchID: branch.String(), FileID: head.FileID,
	})
	if err != nil {
		return out, false, err
	}
	operations := make(map[string]db.GetSourceOperationRow)
	for _, attr := range attrs {
		effect, effectErr := q.GetSourceEffect(ctx, attr.EffectID)
		if errors.Is(effectErr, sql.ErrNoRows) {
			continue
		}
		if effectErr != nil {
			return out, false, effectErr
		}
		operation, ok := operations[effect.OperationID]
		if !ok {
			operation, effectErr = q.GetSourceOperation(ctx, effect.OperationID)
			if effectErr != nil {
				return out, false, effectErr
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
	if comp == nil {
		return out, true, nil
	}
	out, err = comp.savedTextAttribution(ctx, projectID, head.VersionID, out)
	return out, err == nil, err
}
