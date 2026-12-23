package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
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
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	testutil.FailErr(t, "require confined command execution", confine.RequireApplied(confine.Enforcing()))
	p := newProgramHost(t, gate.PostureBalanced)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	state, err := configdir.Root()
	testutil.FailErr(t, "resolve isolated host state", err)
	target := filepath.Join(state, "review-fixture")
	canonicalTarget := filepath.Join(fspath.CanonicalPath(state), "review-fixture")
	testutil.FailErr(t, "seed host fixture", os.WriteFile(target, []byte("original"), 0o600))
	stateAlias := filepath.Join(t.TempDir(), "state-alias")
	testutil.FailErr(t, "create symlinked state alias", os.Symlink(state, stateAlias))
	aliasedTarget := filepath.Join(stateAlias, "review-fixture")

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
			name: "native read via symlinked parent", script: "cat '" + aliasedTarget + "'",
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
				plan.Subject.Targets[0].Label != canonicalTarget || !controlPlaneTargetKind(plan.Subject.Targets[0].Kind) ||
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

// Each command the catalog declares as an exact file reader opens a protected
// file after its review, and refuses a form it lacks instead of starting the
// installed program of the same name.
func TestExactFileReadersOpenReviewedFilesThemselves(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	testutil.FailErr(t, "require confined command execution", confine.RequireApplied(confine.Enforcing()))
	p := newProgramHost(t, gate.PostureBalanced)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	state, err := configdir.Root()
	testutil.FailErr(t, "resolve isolated host state", err)
	target := filepath.Join(state, "exact-reader-fixture")
	testutil.FailErr(t, "seed host fixture", os.WriteFile(target, []byte("original\n"), 0o600))
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "read command catalog", err)
	readers := 0
	for _, spec := range catalog.Commands {
		if !spec.OpensExactFiles {
			continue
		}
		readers++
		t.Run(spec.Name, func(t *testing.T) {
			s := p.program(t, spec.Name+" '"+target+"'", "")
			if cards := runCommandWithApprovals(t, s, "recommended"); len(cards) != 1 {
				t.Errorf("reviewed read raised %d questions, want 1", len(cards))
			}
			if outcome := s.outcome(t, "program-1"); outcome.Status != 0 || !strings.Contains(outcome.Stdout, "original") {
				t.Errorf("reviewed read: %+v", outcome)
			}
			s = p.program(t, spec.Name+" "+spec.Unsupported.Words[0]+" '"+target+"'", "")
			runCommandWithApprovals(t, s, "recommended")
			if outcome := s.outcome(t, "program-1"); outcome.Refusal == nil || outcome.NativeGaps != 0 || strings.Contains(outcome.Stdout, "original") {
				t.Errorf("form the reader lacks: %+v", outcome)
			}
		})
	}
	if readers == 0 {
		t.Fatal("the catalog declares no exact file reader")
	}
}

func controlPlaneTargetKind(kind wire.ApprovalTargetKind) bool {
	return kind == wire.ApprovalTargetKindControlPlaneRead || kind == wire.ApprovalTargetKindControlPlaneWrite
}
