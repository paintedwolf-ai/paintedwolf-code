package sourceview

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// maxSavesDuringRun bounds the saves of others that one command answers for.
const maxSavesDuringRun = 100

// ReportSavesDuring names the files that a person or another agent saved after
// the ordinal and that no longer hold what was saved. A program writes unseen, so
// the host can only look when it has ended.
func ReportSavesDuring(ctx context.Context, tc tools.ToolContext, ordinal int64) {
	history := tc.Source.History
	if history.Files == nil || history.Reads == nil {
		return
	}
	saves, err := history.Files.EffectsForBriefClass(ctx, tc.Identity.ProjectID, tc.Identity.SessionID, false, ordinal, math.MaxInt64, maxSavesDuringRun)
	if err != nil {
		slog.WarnContext(ctx, "saves during a program are not known", "error", err)
		return
	}
	var lost []UnseenChange
	seen := map[string]bool{}
	for _, save := range saves {
		if seen[save.FileID] || save.AfterVersionID == "" {
			continue
		}
		seen[save.FileID] = true
		if change, gone := lostSave(ctx, tc, save); gone {
			lost = append(lost, change)
		}
	}
	ReportReplaced(ctx, tc, lost...)
}

// lostSave reports whether a file that the session knows lost what was saved.
func lostSave(ctx context.Context, tc tools.ToolContext, save sourceledger.Effect) (UnseenChange, bool) {
	for _, root := range tc.Source.Roots {
		if root.ID != save.RootID {
			continue
		}
		abs := filepath.Join(root.Path, filepath.FromSlash(save.Path))
		branch, rootID, rel, ok := LedgerLocation(tc, abs)
		if !ok || branch != save.BranchID || rootID != save.RootID || rel != save.Path {
			return UnseenChange{}, false
		}
		saved, ok := newestSave(ctx, tc, save)
		if !ok {
			return UnseenChange{}, false
		}
		pin, read := lastRead(ctx, tc, abs)
		if read && pin.SHA256 == saved.ContentSHA256 || !read && !slices.Contains(KnownFilesUnder(ctx, tc, root.Path), abs) {
			return UnseenChange{}, false
		}
		change := UnseenChange{
			replaced: Replaced{Abs: abs, SHA256: saved.ContentSHA256}, sha: saved.ContentSHA256, duringRun: true,
			display: tc.WrittenPath(abs), label: labelOf(root), branch: branch, rootID: rootID, rel: rel, fileID: save.FileID,
		}
		change.addVersion(saved, tc.Identity.SessionID)
		if !change.person && len(change.agents) == 0 {
			return UnseenChange{}, false
		}
		now, err := storedDigest(abs, root.Path, filepath.FromSlash(save.Path))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.DebugContext(ctx, "file saved during a program is not readable", "error", err)
			return UnseenChange{}, false
		}
		return change, now != saved.ContentSHA256
	}
	return UnseenChange{}, false
}

// newestSave returns the saved version, unless the session itself changed the
// file after it. What command windows observed is the program's own writing.
func newestSave(ctx context.Context, tc tools.ToolContext, save sourceledger.Effect) (sourceledger.Version, bool) {
	recorded, err := tc.Source.History.Files.QueryFileVersions(ctx, tc.Identity.ProjectID, save.FileID, maxVersionsSinceRead, 0)
	if err != nil {
		slog.WarnContext(ctx, "versions of a saved file are not known", "error", err)
		return sourceledger.Version{}, false
	}
	for _, version := range recorded.Versions {
		if version.BranchID == save.BranchID && version.CommandWindowID == "" {
			return version, version.ID == save.AfterVersionID && version.Landing == sourceledger.LandingWorkingFile
		}
	}
	return sourceledger.Version{}, false
}

// storedDigest is the digest of the regular file at abs, which is rel under root,
// or "" for anything else. None of the content goes on to the agent.
func storedDigest(abs, root, rel string) (string, error) {
	info, err := os.Lstat(abs)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", nil
	}
	file, err := projectpaths.OpenForHost(root, rel)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}
