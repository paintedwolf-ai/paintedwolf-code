package project

import (
	"context"

	"github.com/lycaon/lycaon/internal/visual"
)

// CoverBinding adapts Registry to visual.CoverBinding.
type CoverBinding struct {
	Registry Registry
}

var _ visual.CoverBinding = CoverBinding{}

func (b CoverBinding) SetCover(ctx context.Context, projectID string, cover visual.Cover) error {
	if b.Registry == nil {
		return nil
	}
	_, err := b.Registry.SetCover(ctx, projectID, cover.ArtifactID, cover.RootSessionID, string(cover.Source), cover.UpdatedAt)
	return err
}
