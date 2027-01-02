package commands

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestCommandReviewsExactProtectedAttachmentFromScratch(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	state, err := configdir.Root()
	testutil.FailErr(t, "resolve isolated host state", err)
	dir := filepath.Join(state, "review-attachment")
	testutil.FailErr(t, "create protected attachment", os.Mkdir(dir, 0o700))
	dir = fspath.CanonicalPath(dir)
	target := filepath.Join(dir, "fixture")
	testutil.FailErr(t, "seed protected fixture", os.WriteFile(target, []byte("reviewed text"), 0o600))
	s := p.withClientAt(t, dir, programModel(nil), wire.CreateSessionRequest{}, "")
	project, err := p.h.Server.Sources.Workspace.ProjectRegistry.Get(t.Context(), s.project)
	testutil.FailErr(t, "load protected project", err)
	roots := project.SourceRoots()
	if len(roots) != 1 || roots[0].Label == "" {
		t.Fatalf("expected one named attachment, got %+v", roots)
	}
	operand := "@" + roots[0].Label + "/fixture"
	resolved, _, err := projectpaths.ResolveProtectedAttachmentPath(roots, operand, false)
	testutil.FailErr(t, "resolve exact fixture under its attachment", err)
	if resolved != target {
		t.Fatalf("exact fixture resolves to %q, want %q", resolved, target)
	}
	p.models.use(s.session, programModel(map[string]any{"command": "cat '" + operand + "'"}))
	cards := runCommandWithApprovals(t, s, "recommended")
	if len(cards) != 1 {
		t.Fatalf("expected one exact attachment review, got %d", len(cards))
	}
	plan := cards[0].ToolApproval.Plan
	if plan.Subject.Kind != wire.ApprovalSubjectKindPathAccess || len(plan.Subject.Targets) != 1 ||
		plan.Subject.Targets[0].Label != target || !controlPlaneTargetKind(plan.Subject.Targets[0].Kind) ||
		len(plan.Options) != 1 || plan.Options[0].Rung != wire.ApprovalOptionRungOnce {
		t.Fatalf("unexpected attachment review: %+v", plan)
	}
	if outcome := s.outcome(t, "program-1"); outcome.Status != 0 || outcome.Stdout != "reviewed text" {
		t.Fatalf("reviewed attachment outcome: %+v", outcome)
	}
}

func TestCommandReviewsExactControlPlaneFileForOneUse(t *testing.T) {
	admissiontest.Require(t)
	p := newProgramHost(t, gate.PostureBalanced)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	state, err := configdir.Root()
	testutil.FailErr(t, "resolve isolated host state", err)
	target := filepath.Join(state, "review-fixture")
	testutil.FailErr(t, "seed host fixture", os.WriteFile(target, []byte("original"), 0o600))

	for _, tc := range []struct {
		name, field, script, stdout, contents string
		create                                bool
		kind                                  wire.ApprovalSubjectKind
	}{
		{
			name: "read", field: "read_path", script: "external -- /bin/cat '" + target + "'",
			stdout: "original", contents: "original", kind: wire.ApprovalSubjectKindPathAccess,
		},
		{
			name: "native read", script: "cat '" + target + "'",
			stdout: "original", contents: "original", kind: wire.ApprovalSubjectKindPathAccess,
		},
		{
			name: "write", field: "write_root",
			script:   `external -- /bin/sh -c 'printf reviewed > "$1"' fixture '` + target + "'",
			contents: "reviewed", kind: wire.ApprovalSubjectKindPathAccess,
		},
		{
			name: "create", field: "write_root",
			script:   `external -- /bin/sh -c 'printf created > "$1"' fixture '` + target + "'",
			contents: "created", create: true, kind: wire.ApprovalSubjectKindPathAccess,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.create {
				testutil.FailErr(t, "leave exact host fixture absent", os.Remove(target))
			}
			args := map[string]any{"command": tc.script}
			if tc.field != "" {
				args["capability_request"] = map[string]any{tc.field: target}
			}
			s := p.programWithArgs(t, args, wire.CreateSessionRequest{}, "")
			cards := runCommandWithApprovals(t, s, "recommended")
			if len(cards) != 1 {
				t.Fatalf("expected one exact protected file review, got %d", len(cards))
			}
			plan := cards[0].ToolApproval.Plan
			if plan.Subject.Kind != tc.kind || len(plan.Subject.Targets) != 1 ||
				plan.Subject.Targets[0].Label != target || !controlPlaneTargetKind(plan.Subject.Targets[0].Kind) ||
				plan.Subject.Targets[0].Details["create"] != tc.create ||
				len(plan.Options) != 1 ||
				plan.Options[0].Rung != wire.ApprovalOptionRungOnce {
				t.Fatalf("unexpected protected file review: %+v", plan)
			}
			outcome := s.outcome(t, "program-1")
			if outcome.Status != 0 || outcome.Stdout != tc.stdout {
				t.Fatalf("reviewed command outcome: %+v", outcome)
			}
			body, err := os.ReadFile(target)
			testutil.FailErr(t, "read isolated fixture", err)
			if string(body) != tc.contents {
				t.Fatalf("protected fixture = %q, want %q", body, tc.contents)
			}
		})
	}
}

// A yes for one exact file in the recovery store opens that file and nothing
// beside it.
func TestCommandReviewsOneExactRecoveryFile(t *testing.T) {
	admissiontest.Require(t)
	p := newProgramHost(t, gate.PostureBalanced)
	project := fspath.CanonicalPath(outsideCommandFolder(t))
	store := settingsoverlay.RecoveryDir(project)
	testutil.FailErr(t, "create store", os.MkdirAll(store, 0o700))
	target, other := filepath.Join(store, "named"), filepath.Join(store, "other")
	for _, path := range []string{target, other} {
		testutil.FailErr(t, "seed "+path, os.WriteFile(path, []byte("original"), 0o600))
	}
	s := p.withClientAt(t, project, programModel(map[string]any{
		"command":            `external -- /bin/sh -c 'printf reviewed > "$1"; printf reviewed > "$2"' fixture '` + target + "' '" + other + "'",
		"capability_request": map[string]any{"write_root": target},
	}), wire.CreateSessionRequest{}, "")
	cards := runCommandWithApprovals(t, s, "recommended")
	if len(cards) != 1 {
		t.Fatalf("expected one exact recovery file review, got %d", len(cards))
	}
	if targets := cards[0].ToolApproval.Plan.Subject.Targets; len(targets) != 1 || targets[0].Label != target {
		t.Fatalf("the card names %+v, want only %s", targets, target)
	}
	for path, want := range map[string]string{target: "reviewed", other: "original"} {
		body, err := os.ReadFile(path)
		testutil.FailErr(t, "read "+path, err)
		if string(body) != want {
			t.Errorf("%s = %q, want %q", path, body, want)
		}
	}
}

func controlPlaneTargetKind(kind wire.ApprovalTargetKind) bool {
	return kind == wire.ApprovalTargetKindControlPlaneRead || kind == wire.ApprovalTargetKindControlPlaneWrite
}
