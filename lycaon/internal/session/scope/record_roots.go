package scope

import (
	"context"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/recordcommits"
)

// RecordRoots opens the investigation databases that record commits name. A
// worker's roots live in its parent chat's folder.
func (m *Service) RecordRoots() recordcommits.Roots { return recordRoots{m} }

type recordRoots struct{ m *Service }

func (r recordRoots) HoldRoot(ctx context.Context, sessionID, rootID string) (recordcommits.HeldRoot, error) {
	m := r.m
	if m.databases == nil {
		return nil, workspace.ErrUnavailable
	}
	sess, err := m.store.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return nil, workspace.ErrUnavailable
	}
	assignment, ok := m.databaseAssignment(ctx, sess, "")
	if !ok {
		return nil, workspace.ErrUnavailable
	}
	name, err := m.databases.SessionName(ctx, assignment.owner)
	if err != nil {
		return nil, err
	}
	dir, err := m.databases.DatabasePath(name)
	if err != nil {
		return nil, err
	}
	d := m.databaseViews.get(assignment.owner, name, dir, m.databases)
	if d == nil {
		return nil, workspace.ErrUnavailable
	}
	return d.HoldRoot(ctx, rootID)
}
