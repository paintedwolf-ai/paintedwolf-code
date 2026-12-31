package testfixture

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
)

// SourceLedger supplies recording and history fixtures without a database.
type SourceLedger struct {
	tools.SourceFileHistory
	Heads        map[string]sourceledger.BranchHead
	HeadErr      error
	Effects      map[string][]sourceledger.Effect
	Attribution  map[string]sourceledger.AttributionResult
	Authored     map[string][]string
	Floor        int64
	FloorFound   bool
	Versions     map[string]sourceledger.RestorableVersion
	FileVersions map[string][]sourceledger.Version
	Comparisons  map[string]sourceledger.Comparison
	Deleted      map[string]sourceledger.DeletedPath
	EffectsErr   error
}

func (f *SourceLedger) Record(context.Context, sourceledger.RecordInput) error { return nil }
func (f *SourceLedger) Prepare(context.Context, []sourceledger.RecordInput) (sourceledger.PreparedRecording, error) {
	return PreparedCapture(func(context.Context, *sql.Tx) (sourceledger.TrackedFile, error) {
		return sourceledger.TrackedFile{}, nil
	}), nil
}

func (f *SourceLedger) ReadRestorableVersion(_ context.Context, projectID, versionID string) (sourceledger.RestorableVersion, error) {
	if f.Versions == nil {
		return sourceledger.RestorableVersion{}, sourceledger.ErrHistoryNotFound
	}
	ver, ok := f.Versions[versionID]
	if !ok {
		return sourceledger.RestorableVersion{}, sourceledger.ErrHistoryNotFound
	}
	if ver.ProjectID != "" && ver.ProjectID != projectID {
		return sourceledger.RestorableVersion{}, sourceledger.ErrHistoryNotFound
	}
	return ver, nil
}

func (f *SourceLedger) CompareVersions(_ context.Context, projectID, versionID string) (sourceledger.Comparison, error) {
	if f.Comparisons != nil {
		if comp, ok := f.Comparisons[versionID]; ok {
			return comp, nil
		}
	}
	return sourceledger.Comparison{}, sourceledger.ErrHistoryNotFound
}

func (f *SourceLedger) CompareVersionPair(_ context.Context, projectID, beforeID, afterID string) (sourceledger.Comparison, error) {
	if f.Comparisons != nil {
		if comp, ok := f.Comparisons[beforeID+"->"+afterID]; ok {
			return comp, nil
		}
		if comp, ok := f.Comparisons[afterID+"->"+beforeID]; ok {
			return sourceledger.Comparison{Before: comp.After, After: comp.Before}, nil
		}
		if comp, ok := f.Comparisons[afterID]; ok {
			return comp, nil
		}
		if beforeID == afterID {
			side := sourceledger.ComparisonSide{VersionID: beforeID, Path: "main.go"}
			return sourceledger.Comparison{Before: side, After: side}, nil
		}
	}
	return sourceledger.Comparison{}, sourceledger.ErrHistoryNotFound
}

func (f *SourceLedger) ResolveHead(_ context.Context, _ string, _ sourcebranch.ID, rootID, path string) (sourceledger.BranchHead, error) {
	if f.HeadErr != nil {
		return sourceledger.BranchHead{}, f.HeadErr
	}
	head, ok := f.Heads[rootID+"/"+path]
	if !ok {
		return sourceledger.BranchHead{}, sourceledger.ErrHistoryNotFound
	}
	return head, nil
}

func (f *SourceLedger) SessionActivityFloor(context.Context, string, string) (int64, bool, error) {
	return f.Floor, f.FloorFound, nil
}

func (f *SourceLedger) GitTransitionsByIDs(context.Context, []string) (map[string]sourceledger.GitTransition, error) {
	return nil, nil
}

func (f *SourceLedger) QueryFileEffects(_ context.Context, _ string, branch sourcebranch.ID, fileID string, afterOrdinal, beforeOrdinal int64, limit int) (sourceledger.FileEffectsResult, error) {
	out := sourceledger.FileEffectsResult{}
	if f.EffectsErr != nil {
		return out, f.EffectsErr
	}
	for _, effect := range f.Effects[fileID] {
		if effect.BranchID != branch || effect.Ordinal <= afterOrdinal || (beforeOrdinal != 0 && effect.Ordinal >= beforeOrdinal) {
			continue
		}
		if len(out.Effects) == limit {
			out.NextBeforeOrdinal = out.Effects[limit-1].Ordinal
			break
		}
		out.Effects = append(out.Effects, effect)
	}
	return out, nil
}

func (f *SourceLedger) QueryAttribution(_ context.Context, _ string, _ sourcebranch.ID, rootID, path string) (sourceledger.AttributionResult, error) {
	return f.Attribution[rootID+"/"+path], nil
}

func (f *SourceLedger) QueryFileVersions(_ context.Context, _, fileID string, limit int, _ int64) (sourceledger.FileVersionsResult, error) {
	versions := f.FileVersions[fileID]
	if len(versions) > limit {
		versions = versions[:limit]
	}
	return sourceledger.FileVersionsResult{FileID: fileID, Versions: versions}, nil
}

func (f *SourceLedger) SessionAuthoredPaths(_ context.Context, _, _, rootID string) ([]string, error) {
	return f.Authored[rootID], nil
}

// WriteFile writes a fixture file and returns its path and content hash.
func WriteFile(t *testing.T, dir, name, content string) (abs, sha string) {
	t.Helper()
	abs = filepath.Join(dir, name)
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: dir, Rel: name},
		Source:   strings.NewReader(content),
		Mode:     0o644,
	})
	testutil.FailErr(t, "write fixture", err)
	return abs, textfile.SHA256([]byte(content))
}

// LedgerContext is a tool context whose source history comes from the ledger.
func LedgerContext(dir string, ledger *SourceLedger) tools.ToolContext {
	tctx := Context(dir)
	tctx.Identity.ProjectID = "p1"
	tctx.Source.SourceLedger = ledger
	tctx.Source.History = tools.SourceHistory{Files: ledger, Comparison: ledger, Git: ledger, Authorship: ledger}
	return tctx
}

// PreparedCapture commits a prepared recording with the given function.
type PreparedCapture func(context.Context, *sql.Tx) (sourceledger.TrackedFile, error)

func (p PreparedCapture) CommitTx(ctx context.Context, tx *sql.Tx) (sourceledger.TrackedFile, error) {
	return p(ctx, tx)
}
func (p PreparedCapture) Close() {}
func (f *SourceLedger) ResolveDeletedPath(_ context.Context, _ string, _ sourcebranch.ID, rootID, path string) (sourceledger.DeletedPath, error) {
	if deleted, ok := f.Deleted[rootID+"/"+path]; ok {
		return deleted, nil
	}
	return sourceledger.DeletedPath{}, sourceledger.ErrHistoryNotFound
}

func (f *SourceLedger) ResolveHeadByFile(context.Context, string, sourcebranch.ID, string) (sourceledger.BranchHead, error) {
	return sourceledger.BranchHead{}, sourceledger.ErrHistoryNotFound
}
func (f *SourceLedger) TurnCheckpoint(context.Context, string, string, int) (sourceledger.Checkpoint, bool, error) {
	return sourceledger.Checkpoint{}, false, nil
}
func (f *SourceLedger) PresentFiles(context.Context, string, sourcebranch.ID, string) ([]string, error) {
	return nil, nil
}

func (f *SourceLedger) StoredVersions(context.Context, string, []string) (map[string]sourceledger.StoredVersion, error) {
	return nil, nil
}

func (f *SourceLedger) EffectsForBriefClass(context.Context, string, string, bool, int64, int64, int) ([]sourceledger.Effect, error) {
	return nil, nil
}
func (f *SourceLedger) EffectsBetweenOnBranch(context.Context, string, map[string]sourcebranch.ID, int64, int64, int) ([]sourceledger.Effect, error) {
	return nil, nil
}
func (f *SourceLedger) OldestPathEffectAfterOnBranch(context.Context, string, sourcebranch.ID, string, string, int64) (sourceledger.FileEffectBounds, bool, error) {
	return sourceledger.FileEffectBounds{}, false, nil
}

func (f *SourceLedger) OldestFileEffectAfterOnBranch(context.Context, string, sourcebranch.ID, string, int64) (sourceledger.FileEffectBounds, bool, error) {
	return sourceledger.FileEffectBounds{}, false, nil
}
func (f *SourceLedger) GitTransitionsBetween(context.Context, string, int64, int64, int) ([]sourceledger.GitTransition, error) {
	return nil, nil
}
