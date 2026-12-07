package capabilityadmin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/hitl"
)

func (s *Installation) installWriteRootChat(ctx context.Context, checkpointID string, delta hitl.ApprovalAuthorityDelta) (func(), error) {
	createdIDs, createdFiles, undoEntries, err := realizeApprovedCreations(ctx, delta.CreateDirectories, delta.WriteRoots)
	if err != nil {
		return nil, err
	}
	chat := delta.ChatSession()
	revoke := func() { _, _ = s.WriteRoots.RevokeByIDInstalledBy(delta.Grant.ID, checkpointID) }
	created := false
	for _, root := range delta.WriteRoots {
		expiry := chatExpiry(delta.TTLSeconds)
		id := createdIDs[root]
		if id == "" || createdFiles[root] {
			created = s.WriteRoots.GrantChat(chat, root, delta.Grant.ID, checkpointID, expiry) || created
			continue
		}
		if !s.WriteRoots.GrantCreatedDirectory(chat, root, id, delta.Grant.ID, checkpointID, expiry) {
			revoke()
			undoEntries()
			return nil, fmt.Errorf("created directory changed before authority installation")
		}
		created = true
	}
	if !created {
		undoEntries()
		return nil, nil
	}
	return func() {
		revoke()
		undoEntries()
	}, nil
}

func realizeApprovedCreations(
	ctx context.Context,
	entries []hitl.ApprovedWriteRootCreation,
	roots []string,
) (map[string]string, map[string]bool, func(), error) {
	createdIDs := make(map[string]string, len(entries))
	createdFiles := make(map[string]bool, len(entries))
	var undos []func()
	undoEntries := func() {
		for i := len(undos) - 1; i >= 0; i-- {
			undos[i]()
		}
	}
	for _, entry := range entries {
		if createdIDs[entry.Path] != "" || !creationCoveredByRoots(entry, roots) {
			undoEntries()
			return nil, nil, nil, fmt.Errorf("creation entry is not covered by approved write roots")
		}
		parentID := entry.ParentIdentity
		if parentID == "" {
			parentID = createdIDs[filepath.Dir(entry.Path)]
		}
		id, undo, err := realizeApprovedEntry(ctx, entry, parentID)
		if err != nil {
			undoEntries()
			return nil, nil, nil, err
		}
		createdIDs[entry.Path] = id
		if entry.File {
			createdFiles[entry.Path] = true
		}
		if undo != nil {
			undos = append(undos, undo)
		}
	}
	return createdIDs, createdFiles, undoEntries, nil
}

func creationCoveredByRoots(entry hitl.ApprovedWriteRootCreation, roots []string) bool {
	for _, root := range roots {
		if confine.PathAtOrUnder(entry.Path, root) {
			return true
		}
		if !entry.File && confine.PathAtOrUnder(root, entry.Path) {
			return true
		}
	}
	return false
}

func realizeApprovedEntry(ctx context.Context, entry hitl.ApprovedWriteRootCreation, parentID string) (string, func(), error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if !filepath.IsAbs(entry.Path) || filepath.Clean(entry.Path) != entry.Path || parentID == "" {
		return "", nil, fmt.Errorf("invalid approved creation target")
	}
	if entry.File {
		if confine.ControlPlaneWriteDenied(entry.Path) {
			return "", nil, fmt.Errorf("approved file no longer passes the write boundary")
		}
	} else {
		if refused, _ := confine.GrantedWriteRootRefused(entry.Path); refused {
			return "", nil, fmt.Errorf("approved directory no longer passes the write boundary")
		}
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(entry.Path))
	if err != nil || filepath.Join(parent, filepath.Base(entry.Path)) != entry.Path {
		return "", nil, fmt.Errorf("approved creation parent changed")
	}
	if hitl.RestoringChatGrant(ctx) {
		return "", nil, fmt.Errorf("created entry authority requires fresh review after restart")
	}
	loc := fseffect.Location{Root: parent, Rel: filepath.Base(entry.Path)}
	if entry.File {
		mode := os.FileMode(0o666)
		if confine.ClassifyBlockedWrite(entry.Path).Kind != confine.WriteSubjectOrdinary {
			mode = 0o600
		}
		identity, undo, err := fseffect.CreateApprovedFile(loc, parentID, mode)
		if err != nil {
			return "", nil, fmt.Errorf("create approved file: %w", err)
		}
		return identity, undo, nil
	}
	identity, undo, err := fseffect.MkdirApproved(loc, parentID)
	if err != nil {
		return "", nil, fmt.Errorf("create approved directory: %w", err)
	}
	return identity, undo, nil
}
