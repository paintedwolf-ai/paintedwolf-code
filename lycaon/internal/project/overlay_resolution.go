package project

import (
	"errors"
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/pkg/api"
)

// OverlayResolution holds ordered project overlay roots.
type OverlayResolution struct {
	Primary projectroot.RootRef
	Active  projectroot.RootRef
	Roots   []projectroot.RootRef
	Paths   []string
}

// ResolveOverlay returns primary and active overlay roots.
func ResolveOverlay(roots []projectroot.RootRef, activeRootID string) (OverlayResolution, error) {
	if len(roots) == 0 {
		return OverlayResolution{}, nil
	}
	primary, err := projectroot.PrimaryRoot(roots)
	if err != nil {
		return OverlayResolution{}, fmt.Errorf("resolve project overlay primary root: %w", err)
	}
	active, err := projectroot.ActiveRoot(roots, activeRootID)
	if err != nil {
		active = primary
	}
	paths := []string{primary.Path}
	if active.Path != primary.Path {
		paths = append(paths, active.Path)
	}
	return OverlayResolution{
		Primary: primary,
		Active:  active,
		Roots:   append([]projectroot.RootRef(nil), roots...),
		Paths:   paths,
	}, nil
}

// ResolveProjectOverlay returns a registered project's overlay roots.
func ResolveProjectOverlay(p *Project, activeRootID string) (OverlayResolution, error) {
	return ResolveOverlay(RootRefsFrom(p), activeRootID)
}

// CompatibleProjectOverlay returns a registered project's overlay roots once
// their formats are known to load.
func CompatibleProjectOverlay(p *Project, activeRootID string) (OverlayResolution, error) {
	overlay, err := ResolveProjectOverlay(p, activeRootID)
	if err != nil {
		return OverlayResolution{}, err
	}
	if err := overlay.CheckCompatibility(); err != nil {
		return OverlayResolution{}, LocateFormatError(err, p.ID, overlay.Roots)
	}
	return overlay, nil
}

// LocateFormatError states where in the project the file of an overlay format
// error is. Other errors and files outside roots stay as they are.
func LocateFormatError(err error, projectID string, roots []projectroot.RootRef) error {
	return LocateWorktreeFormatError(err, projectID, nil, roots)
}

// LocateWorktreeFormatError states where an overlay format error's file is,
// attaching worktreeID (from worktreeForRoot, if non-nil) to the navigation
// target in one shared place for both session and request scopes.
func LocateWorktreeFormatError(err error, projectID string, worktreeForRoot func(rootID string) string, roots []projectroot.RootRef) error {
	var format *settingsoverlay.FormatError
	if !errors.As(err, &format) || format.File != nil {
		return err
	}
	for _, root := range roots {
		if settingsoverlay.FormatPath(root.Path) != format.Path {
			continue
		}
		kind := api.NavigationEntryKindFile
		if info, statErr := os.Stat(format.Path); statErr == nil && info.IsDir() {
			kind = api.NavigationEntryKindFolder
		}
		wtID := ""
		if worktreeForRoot != nil {
			wtID = worktreeForRoot(root.ID)
		}
		located := *format
		located.File = &api.NavigationTarget{
			ProjectID: projectID, RootID: root.ID, WorktreeID: wtID, Path: settingsoverlay.Rel(settingsoverlay.FormatFileName), EntryKind: kind,
		}
		return &located
	}
	return err
}

// CheckCompatibility validates every resolved overlay format.
func (r OverlayResolution) CheckCompatibility() error {
	return settingsoverlay.CheckFormats(r.Paths)
}
