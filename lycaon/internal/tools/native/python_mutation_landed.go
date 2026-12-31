package native

import (
	"context"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/textfile"
)

// After a stop, a change that had begun is made or it is not. It is made when
// the disk is what it was to become. Otherwise it is made now, unless the disk
// is not what the program was based on either.

func landedRevision(root pythondocuments.HostRootConfig, target pythonruntime.CanonicalTarget, sha256 string) pythondocuments.DocumentRevision {
	backingID, modNano, hasMod := observeBackingMeta(diskPath(root, target))
	return pythondocuments.DocumentRevision{
		DocumentID: target.DocumentID, RootID: target.RootID, Branch: target.Branch, DiskSHA256: sha256,
		BackingIdentity: backingID, ModTimeUnixNano: modNano, HasModTime: hasMod,
	}
}

func diskPath(root pythondocuments.HostRootConfig, target pythonruntime.CanonicalTarget) string {
	return filepath.Join(root.Dir, filepath.FromSlash(target.RelPath))
}

func fileIs(ctx context.Context, root pythondocuments.HostRootConfig, target pythonruntime.CanonicalTarget, sha256 string) bool {
	file, err := fseffect.OpenRead(fseffect.Location{Root: root.Dir, Rel: filepath.FromSlash(target.RelPath)})
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	found, err := streamFileSHA256(ctx, file)
	return err == nil && found == sha256
}

func entryAbsent(root pythondocuments.HostRootConfig, target pythonruntime.CanonicalTarget) bool {
	_, err := os.Lstat(diskPath(root, target))
	return os.IsNotExist(err)
}

func isFolder(root pythondocuments.HostRootConfig, target pythonruntime.CanonicalTarget) bool {
	info, err := os.Lstat(diskPath(root, target))
	return err == nil && info.IsDir()
}

// WriteLanded implements pythondocuments.MutationDoor.
func (d *PythonMutationDoor) WriteLanded(req pythondocuments.PublishWriteRequest) (pythondocuments.PublishResult, bool) {
	return d.writeLanded(context.Background(), req)
}

func (d *PythonMutationDoor) writeLanded(ctx context.Context, req pythondocuments.PublishWriteRequest) (pythondocuments.PublishResult, bool) {
	root, err := d.rootFor(req.Target)
	sha := textfile.SHA256(req.Bytes)
	if err != nil || !fileIs(ctx, root, req.Target, sha) {
		return pythondocuments.PublishResult{}, false
	}
	return pythondocuments.PublishResult{CommittedRevision: landedRevision(root, req.Target, sha), BytesWritten: int64(len(req.Bytes))}, true
}

func removedEntry(target pythonruntime.CanonicalTarget) pythondocuments.PublishResult {
	return pythondocuments.PublishResult{
		CommittedRevision: pythondocuments.DocumentRevision{DocumentID: target.DocumentID, RootID: target.RootID, Branch: target.Branch, Absent: true},
	}
}

func removalLanded(root pythondocuments.HostRootConfig, target pythonruntime.CanonicalTarget) (pythondocuments.PublishResult, bool) {
	return removedEntry(target), entryAbsent(root, target)
}

func renameLanded(ctx context.Context, root pythondocuments.HostRootConfig, req pythondocuments.PublishMoveRequest) (pythondocuments.PublishResult, bool) {
	sha := req.SourceBaseRevision.DiskSHA256
	if !entryAbsent(root, req.Source) || !isFolder(root, req.Target) && (sha == "" || !fileIs(ctx, root, req.Target, sha)) {
		return pythondocuments.PublishResult{}, false
	}
	return pythondocuments.PublishResult{CommittedRevision: landedRevision(root, req.Target, sha)}, true
}

func folderLanded(root pythondocuments.HostRootConfig, target pythonruntime.CanonicalTarget) (pythondocuments.PublishResult, bool) {
	return pythondocuments.PublishResult{CommittedRevision: landedRevision(root, target, "")}, isFolder(root, target)
}

// timedRevision is the entry's own revision with the time it has now.
func timedRevision(root pythondocuments.HostRootConfig, req pythondocuments.PublishSetTimesRequest) pythondocuments.DocumentRevision {
	out := landedRevision(root, req.Target, req.BaseRevision.DiskSHA256)
	out.DocumentID, out.Version, out.UnsavedDraft = req.BaseRevision.DocumentID, req.BaseRevision.Version, req.BaseRevision.UnsavedDraft
	return out
}

// timesLanded cannot tell for an access time alone, which any reading moves.
func timesLanded(root pythondocuments.HostRootConfig, req pythondocuments.PublishSetTimesRequest) (pythondocuments.PublishResult, bool) {
	found := timedRevision(root, req)
	base := req.BaseRevision.BackingIdentity
	landed := req.Modify != nil && found.HasModTime && found.ModTimeUnixNano == req.Modify.UnixNano() && (base == "" || base == found.BackingIdentity)
	return pythondocuments.PublishResult{CommittedRevision: found}, landed
}
