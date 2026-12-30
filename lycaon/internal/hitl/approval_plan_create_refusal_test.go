//go:build darwin || linux

package hitl

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/osrefusal"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestApprovedCreationsForSubjectRejectsUnwritableParentAndAllows0311(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses discretionary directory permissions")
	}
	base := t.TempDir()
	locked := filepath.Join(base, "locked")
	traversable := filepath.Join(base, "TemporaryItems")
	for _, d := range []string{locked, traversable} {
		testutil.FailErr(t, "mkdir "+d, os.Mkdir(d, 0o755))
		t.Cleanup(func() { _ = os.Chmod(d, 0o755) })
	}
	testutil.FailErr(t, "chmod locked 0555", os.Chmod(locked, 0o555))
	testutil.FailErr(t, "chmod traversable 0311", os.Chmod(traversable, 0o311))

	_, err := ApprovedCreationsForSubject(pathgrant.Subject{
		Path:   filepath.Join(locked, "child"),
		Create: []string{filepath.Join(locked, "child")},
	})
	if !errors.Is(err, osrefusal.ErrRefused) {
		t.Fatalf("ApprovedCreationsForSubject on 0555 parent = %v, want osrefusal.ErrRefused", err)
	}

	creations, err := ApprovedCreationsForSubject(pathgrant.Subject{
		Path:   filepath.Join(traversable, "child"),
		Create: []string{filepath.Join(traversable, "child")},
	})
	testutil.FailErr(t, "ApprovedCreationsForSubject on 0311 parent", err)
	if len(creations) != 1 || creations[0].ParentIdentity == "" {
		t.Fatalf("creations on 0311 parent = %+v, want 1 entry with ParentIdentity", creations)
	}
}

func TestApprovalCannotBindAParentThatVanishedAfterSelection(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "parent")
	testutil.FailErr(t, "prepare parent", os.Mkdir(parent, 0o755))
	subject, err := pathgrant.FileToolSubject("write", filepath.Join(parent, "file"), pathgrant.AccessWrite, nil)
	testutil.FailErr(t, "select file", err)
	testutil.FailErr(t, "remove parent after selection", os.Remove(parent))
	plan, err := PathAccessPlan([]pathgrant.Subject{subject}, ProposedAction{})
	var unavailable *CreationError
	if plan != nil || !errors.As(err, &unavailable) || !errors.Is(err, os.ErrNotExist) ||
		unavailable.Parent.Path != filepath.Dir(subject.Path) || unavailable.Parent.Kind != osrefusal.KindNone {
		t.Fatalf("missing parent yielded plan=%v, error=%v, details=%+v", plan, err, unavailable)
	}
}

func TestPathAccessPlanChecksCreationWithoutRecordingHostWriteCreation(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve parent", err)
	destination := filepath.Join(parent, "new.txt")
	subject, err := pathgrant.FileToolSubject("write", destination, pathgrant.AccessWrite, nil)
	testutil.FailErr(t, "select file", err)

	action := ProposedAction{
		Invocation: ActionInvocation{Tool: "write", Files: []string{destination}},
		Scope:      ActionScope{SessionID: "chat"},
	}
	plan, err := PathAccessPlan([]pathgrant.Subject{subject}, action)
	testutil.FailErr(t, "PathAccessPlan without WithPathCreations", err)
	if len(plan.PathSubjects) != 1 || len(plan.PathSubjects[0].Create) != 1 || plan.PathSubjects[0].Create[0] != subject.Path {
		t.Fatalf("plan subjects = %+v, want Create=[%q]", plan.PathSubjects, subject.Path)
	}
	for _, opt := range plan.Options {
		for _, delta := range opt.Authority {
			if len(delta.CreateDirectories) != 0 {
				t.Fatalf("option %q unexpectedly recorded creations without WithPathCreations: %+v", opt.ID, delta.CreateDirectories)
			}
		}
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatalf("PathAccessPlan created destination on disk: %v", err)
	}

	entries, err := ApprovedCreationsForSubject(subject)
	testutil.FailErr(t, "ApprovedCreationsForSubject", err)
	withCreations, err := PathAccessPlan([]pathgrant.Subject{subject}, action, WithPathCreations(subject.Path, entries))
	testutil.FailErr(t, "PathAccessPlan with WithPathCreations", err)
	rec, ok := withCreations.Option(withCreations.RecommendedOptionID)
	if !ok || len(rec.Authority) != 1 || len(rec.Authority[0].CreateDirectories) != 1 || rec.Authority[0].CreateDirectories[0].Path != subject.Path {
		t.Fatalf("recommended option with WithPathCreations = %+v", rec)
	}
}
