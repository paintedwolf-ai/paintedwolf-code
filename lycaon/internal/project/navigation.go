package project

import (
	"context"
	"errors"
	"os"
	"syscall"

	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResolveNavigation validates a fixed destination without catalog discovery. An
// error means the destination could not be checked, and ref is returned as given.
func ResolveNavigation(ctx context.Context, p *Project, ref api.NavigationReference) (api.NavigationReference, error) {
	if err := ctx.Err(); err != nil {
		return ref, err
	}
	switch {
	case ref.Status == api.NavigationAmbiguous:
		// Candidates retain their producer workspace; selecting one validates it there.
		return ref, nil
	case ref.RootID == "":
		ref.Status = api.NavigationUnavailable
		return ref, nil
	default:
		return resolveExactNavigation(p, ref)
	}
}

func resolveExactNavigation(p *Project, ref api.NavigationReference) (api.NavigationReference, error) {
	attached := false
	for _, root := range p.Roots {
		attached = attached || root.ID == ref.RootID
	}
	if !attached {
		ref.Candidates, ref.Status = nil, api.NavigationUnavailable
		return ref, nil
	}
	target, err := navigationTarget(p, ref.RootID, ref.Path)
	if err != nil {
		status, err := NavigationRefusal(err)
		if err != nil {
			return ref, err
		}
		ref.Candidates, ref.Status = nil, status
		return ref, nil
	}
	ref.Candidates = nil
	ref.RootID, ref.Path, ref.EntryKind = target.RootID, target.Path, target.EntryKind
	ref.Status = api.NavigationResolved
	return ref, nil
}

// NavigationRefusal is what a failed open says about a destination. It returns
// err when the failure says nothing about it.
func NavigationRefusal(err error) (api.NavigationStatus, error) {
	if errors.Is(err, projectsource.ErrSourceNotFound) {
		return api.NavigationMissing, nil
	}
	for _, refusal := range []error{
		projectsource.ErrSourceNoRoot, projectsource.ErrSourcePathInvalid, projectsource.ErrSourcePathDenied,
		projectsource.ErrSourcePathAmbiguous, projectsource.ErrSourceIsDirectory, projectsource.ErrSourceExists,
		os.ErrPermission, syscall.ENOTDIR, syscall.ELOOP, syscall.ENAMETOOLONG,
	} {
		if errors.Is(err, refusal) {
			return api.NavigationUnavailable, nil
		}
	}
	return "", err
}

func navigationTarget(p *Project, rootID, rel string) (api.NavigationTarget, error) {
	resolved, err := projectsource.ResolveProjectPath(p, rootID, rel)
	if err != nil {
		return api.NavigationTarget{}, err
	}
	target := api.NavigationTarget{ProjectID: p.ID, RootID: resolved.RootID, Path: resolved.Path, EntryKind: api.NavigationEntryKind(resolved.EntryKind)}
	return target, nil
}
