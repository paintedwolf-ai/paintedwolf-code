package capabilityadmin

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/hitl"
)

func (s *Installation) installWriteRootChat(ctx context.Context, checkpointID string, delta hitl.ApprovalAuthorityDelta) (func(), error) {
	directoryIDs := make(map[string]string, len(delta.CreateDirectories))
	var undos []func()
	undoDirectories := func() {
		for i := len(undos) - 1; i >= 0; i-- {
			undos[i]()
		}
	}
	for _, dir := range delta.CreateDirectories {
		if directoryIDs[dir.Path] != "" || !slices.Contains(delta.WriteRoots, dir.Path) {
			undoDirectories()
			return nil, fmt.Errorf("directory is not an exact write-root target")
		}
		id, undo, err := realizeApprovedDirectory(ctx, dir)
		if err != nil {
			undoDirectories()
			return nil, err
		}
		directoryIDs[dir.Path] = id
		if undo != nil {
			undos = append(undos, undo)
		}
	}
	chat := delta.ChatSession()
	revoke := func() { _, _ = s.WriteRoots.RevokeByIDInstalledBy(delta.Grant.ID, checkpointID) }
	created := false
	for _, root := range delta.WriteRoots {
		expiry := chatExpiry(delta.TTLSeconds)
		id := directoryIDs[root]
		if id == "" {
			created = s.WriteRoots.GrantChat(chat, root, delta.Grant.ID, checkpointID, expiry) || created
			continue
		}
		if !s.WriteRoots.GrantCreatedDirectory(chat, root, id, delta.Grant.ID, checkpointID, expiry) {
			revoke()
			undoDirectories()
			return nil, fmt.Errorf("created directory changed before authority installation")
		}
		created = true
	}
	if !created {
		return nil, nil
	}
	return func() {
		revoke()
		undoDirectories()
	}, nil
}

func realizeApprovedDirectory(ctx context.Context, dir hitl.ApprovedWriteRootCreation) (string, func(), error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if !filepath.IsAbs(dir.Path) || filepath.Clean(dir.Path) != dir.Path || dir.ParentIdentity == "" {
		return "", nil, fmt.Errorf("invalid approved directory target")
	}
	if refused, _ := confine.GrantedWriteRootRefused(dir.Path); refused {
		return "", nil, fmt.Errorf("approved directory no longer passes the write boundary")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir.Path))
	if err != nil || filepath.Join(parent, filepath.Base(dir.Path)) != dir.Path {
		return "", nil, fmt.Errorf("approved directory parent changed")
	}
	if hitl.RestoringChatGrant(ctx) {
		return "", nil, fmt.Errorf("created directory authority requires fresh review after restart")
	}
	identity, undo, err := fseffect.MkdirApproved(fseffect.Location{Root: parent, Rel: filepath.Base(dir.Path)}, dir.ParentIdentity)
	if err != nil {
		return "", nil, fmt.Errorf("create approved directory: %w", err)
	}
	return identity, undo, nil
}
