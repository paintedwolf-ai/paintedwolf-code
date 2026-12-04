package scope

import (
	"context"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
)

type prospectiveDraftKey struct{}

// WithNewDraftProjection supplies the root shape of an uncreated Home project
// solely to read-only prompt assembly. Its path is never created or attached.
func WithNewDraftProjection(ctx context.Context) (context.Context, error) {
	base, err := configdir.UserConfigDir()
	if err != nil {
		return ctx, err
	}
	const label = "Draft"
	root := project.Root{ID: "draft", Label: label, Variable: project.AllocateRootVariable(label, nil, nil), IsPrimary: true, Kind: project.RootKindDraft, Path: enginepaths.DraftWorkspaceUnder(base, ".prospective")}
	p := &project.Project{IsDraft: true, Roots: []project.Root{root}}
	return context.WithValue(ctx, prospectiveDraftKey{}, p), nil
}
