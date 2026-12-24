package toolhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// recordPythonSourceNavAreaReads records exact guest-only workspace reads from
// structured document read records the way a command's reads are recorded. It
// never infers reads from stdout or stderr, and rejects unverified, hidden,
// outside, scratch and clipped inputs.
func recordPythonSourceNavAreaReads(ctx context.Context, tc tools.ToolContext, resp *portablepython.ToolResponse) {
	if tc.Effects.Out == nil || tc.Host.SourceNavDisabled || resp == nil {
		return
	}
	if resp.Stop != nil || resp.ExitCode != 0 || !resp.CleanCompletion || resp.DocumentEvidence == nil {
		return
	}
	reads := resp.DocumentEvidence.Reads()
	if len(reads) == 0 {
		return
	}

	rootByID := make(map[string]projectroot.RootRef, len(tc.Source.Roots))
	for _, r := range tc.Source.Roots {
		if r.Outside || r.ID == "" || r.Path == "" {
			continue
		}
		rootByID[r.ID] = r
	}
	if len(rootByID) == 0 {
		return
	}

	nav := &tc.Effects.Out.Facts.SourceNav
	if nav.InvocationID == "" {
		if id := strings.TrimSpace(tc.Invocation.ID); id != "" {
			nav.InvocationID = id
		} else {
			nav.InvocationID = strings.TrimSpace(tc.Identity.ToolCallID)
		}
	}

	checked := 0
	for _, rec := range reads {
		if ctx.Err() != nil || checked >= sourcenav.MaxInvocationParseBytes {
			break
		}
		size, err := recordPythonAreaRead(ctx, tc, rootByID, nav, rec)
		if err != nil {
			break
		}
		checked += size
	}
}

// recordPythonAreaRead records the lines of one read and returns how many bytes
// it read to check them against the revision that Python was given. An error means
// that nobody could say whether the agent may read the file.
func recordPythonAreaRead(
	ctx context.Context,
	tc tools.ToolContext,
	rootByID map[string]projectroot.RootRef,
	nav *guidance.SourceNavObservation,
	rec pythondocuments.DocumentReadRecord,
) (int, error) {
	if rec.Target.Namespace != pythonruntime.NamespaceWorkspace {
		return 0, nil
	}
	if rec.BytesDeliveredToGuest <= 0 || len(rec.DeliveredRanges) == 0 {
		return 0, nil
	}
	if rec.UnsavedDraft || rec.Revision.Absent || rec.Revision.UnsavedDraft {
		return 0, nil
	}
	expectedSHA := strings.TrimSpace(rec.Revision.DiskSHA256)
	if expectedSHA == "" {
		return 0, nil
	}
	root, ok := rootByID[rec.Target.RootID]
	if !ok {
		return 0, nil
	}
	rel := strings.TrimPrefix(filepath.ToSlash(rec.Target.RelPath), "/")
	if rel == "" || rel == "." || strings.HasPrefix(rel, "../") || strings.Contains(rel, "/../") || hasHiddenPathComponent(rel) {
		return 0, nil
	}
	rootDir, err := tools.CallerRootDir(tc, root)
	if err != nil || strings.TrimSpace(rootDir) == "" {
		return 0, nil
	}
	absPath := filepath.Join(rootDir, filepath.FromSlash(rel))
	if allowed, err := tc.ReadAllowed(ctx, absPath); !allowed {
		return 0, err
	}

	viewID := strings.TrimSpace(rec.Target.Branch)
	if viewID == "" {
		if branch, err := tc.SourceBranch(root.ID); err == nil {
			viewID = strings.TrimSpace(branch.String())
		}
	}
	if viewID == "" {
		viewID = "primary"
	}

	content, verified := readVerifiedWorkspaceBytes(rootDir, rel, expectedSHA)
	if !verified {
		return 0, nil
	}

	viewRoot := filepath.Clean(rootDir)
	allowDiskMetadata := viewRoot != "" && (viewID == "primary" || viewRoot != filepath.Clean(root.Path))
	allowRead := tc.NameAuthority(ctx)

	for _, rng := range rec.DeliveredRanges {
		if rng.Start < 0 || rng.End <= rng.Start || rng.End > int64(len(content)) {
			continue
		}
		firstLine, lastLine, clipped := sourcenav.CompleteDeliveredLineInterval(content, rng.Start, rng.End)
		if clipped {
			continue
		}
		command.RecordObservedAreaRead(ctx, nav, command.ObservedAreaReadInput{
			RootID:            root.ID,
			ViewRoot:          viewRoot,
			ViewID:            viewID,
			FileRel:           rel,
			Revision:          expectedSHA,
			FirstLine:         firstLine,
			LastLine:          lastLine,
			Captured:          content,
			AllowDiskMetadata: allowDiskMetadata,
			AllowRead:         allowRead,
		})
	}
	return len(content), nil
}

func hasHiddenPathComponent(relSlash string) bool {
	for _, part := range strings.Split(relSlash, "/") {
		if strings.HasPrefix(part, ".") && part != "." {
			return true
		}
	}
	return false
}

func readVerifiedWorkspaceBytes(rootDir, relSlash, expectedSHA string) ([]byte, bool) {
	rootFS, err := os.OpenRoot(filepath.Clean(rootDir))
	if err != nil {
		return nil, false
	}
	defer func() { _ = rootFS.Close() }()

	relOS := filepath.FromSlash(relSlash)
	info, err := rootFS.Lstat(relOS)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, false
	}
	if info.Size() <= 0 || info.Size() > sourcenav.MaxRevisionBytes {
		return nil, false
	}
	f, err := rootFS.Open(relOS)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, sourcenav.MaxRevisionBytes+1))
	if err != nil || len(data) == 0 || len(data) > sourcenav.MaxRevisionBytes {
		return nil, false
	}
	sum := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), expectedSHA) {
		return nil, false
	}
	return data, true
}
