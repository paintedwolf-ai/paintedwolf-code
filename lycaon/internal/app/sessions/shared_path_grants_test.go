package sessions_test

import (
	"context"
	"fmt"
	"github.com/lycaon/lycaon/pkg/api"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func requireLiveBoundary(t *testing.T) string {
	t.Helper()
	switch runtime.GOOS {
	case "darwin":
		if testing.Short() {
			t.Skip("darwin + seatbelt sandbox required")
		}
	case "linux":
		// Live Linux confinement runs even in -short mode.
	default:
		t.Skipf("live confinement unsupported on %s", runtime.GOOS)
	}
	self, err := os.Executable()
	testutil.FailErr(t, "os.Executable", err)
	return self
}

func runConfinedShell(t *testing.T, self string, c confine.Confinement, script string, args ...string) (int, string) {
	t.Helper()
	c.Network = confine.NetworkDeny
	c.EgressOff = confine.EgressOffOverride
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	shArgs := append([]string{"-c", script, "--"}, args...)
	cmd, cleanup, err := confinetest.Command(ctx, self, "/bin/sh", shArgs, c)
	testutil.FailErr(t, "confinetest.Command", err)
	defer cleanup()
	out, _ := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		return -1, string(out)
	}
	return cmd.ProcessState.ExitCode(), string(out)
}

type grantCheckpoints struct {
	hitl.CheckpointManager
	gate       *settings.RuleApprovalGate
	selectRung hitl.ApprovalOptionRung
	cardCount  int
}

func (c *grantCheckpoints) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	c.cardCount++
	if req.ApprovalPlan != nil {
		for _, opt := range req.ApprovalPlan.Options {
			if opt.Disabled || opt.Rung != c.selectRung {
				continue
			}
			for _, delta := range opt.Authority {
				if delta.Kind == hitl.AuthorityGrant && delta.Grant != nil {
					g := *delta.Grant
					if !g.Granted() {
						g.GrantedByPersonID = testutil.HostOwner().ID
					}
					if _, err := c.gate.ApplyGrant(g); err != nil {
						return nil, err
					}
				}
			}
			return &hitl.CheckpointResponse{
				CheckpointID: "chk-grant-" + opt.ID,
				Status:       api.CheckpointStatusApproved,
				Result:       &hitl.DecisionResult{Approved: true},
			}, nil
		}
	}
	return &hitl.CheckpointResponse{
		CheckpointID: "chk-grant",
		Status:       api.CheckpointStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true},
	}, nil
}

func (c *grantCheckpoints) PollCheckpoint(_ context.Context, id string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: id,
		Status:       api.CheckpointStatusApproved,
		Result:       &hitl.DecisionResult{Approved: true},
	}, nil
}

func (c *grantCheckpoints) ApprovalReviewSuppressed(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}

func (c *grantCheckpoints) SessionApprovalDenied(_ context.Context, _ string) (bool, error) {
	return false, nil
}

// TestNativeAndCommandWriteCardsShareGrants covers both orders:
//   - Approve on a native write card, then run a command writing the same place:
//     no card, and the write actually succeeds inside the live sandbox.
//   - Approve on a command write card, then run a native write to the same place:
//     no card, and native resolution succeeds.
//
//nolint:funlen // One shared grant followed through native and command cards.
func TestNativeAndCommandWriteCardsShareGrants(t *testing.T) {
	admissiontest.Enable(t)

	for _, rung := range []hitl.ApprovalOptionRung{hitl.ApprovalRungChat, hitl.ApprovalRungDevice} {
		t.Run("native_to_command/"+string(rung), func(t *testing.T) {
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "NewApprovalStoreAt", err)
			ruleGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)

			projectDir := pathgrant.Canonical(t.TempDir())
			outsideDir := pathgrant.Canonical(t.TempDir())
			targetFile := filepath.Join(outsideDir, "shared.txt")
			testutil.FailErr(t, "seed target", os.WriteFile(targetFile, []byte("seed"), 0o600))

			chatID := "chat-n2c-" + string(rung)
			projectID := "proj-n2c"

			// Before the grant, a confined command built from PathGrants must not be able to write targetFile.
			beforeReq := hitl.ActionConfineRequest(hitl.ActionConfineInputs{
				ProjectID:  projectID,
				Roots:      []string{projectDir},
				PathGrants: ruleGate.PathGrants(chatID, projectID),
			})
			beforeConfine, beforeOK := confine.ConfinementFor(beforeReq, "grant_before")

			// 1. Evaluate a native write to targetFile -> must ask.
			nativeAction := hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{
					Tool:              "write",
					Files:             []string{targetFile},
					ResolvedFiles:     []string{targetFile},
					NativePathTargets: []hitl.NativePathTarget{{Path: targetFile, Write: true}},
				},
				Scope: hitl.ActionScope{
					SessionID:     chatID,
					RootSessionID: chatID,
					ProjectID:     projectID,
					ProjectDir:    projectDir,
				},
				Execution: hitl.ActionExecution{
					Contained: hitl.ContainedForRequest(confine.Request{Roots: []string{projectDir}}),
				},
			}
			evalRes, err := ruleGate.Evaluate(t.Context(), nativeAction)
			testutil.FailErr(t, "Evaluate native write", err)
			if !evalRes.Required() {
				t.Fatalf("expected native write to %s to require approval before grant, got %+v", targetFile, evalRes)
			}

			// Approve the matching rung offer on the native write card.
			offers, offerErr := ruleGate.GrantOffers(nativeAction, evalRes)
			testutil.FailErr(t, "build approval offers", offerErr)
			var chosen *hitl.ApprovalGrantOffer
			for i := range offers {
				if offers[i].Rung == rung {
					chosen = &offers[i]
					break
				}
			}
			if chosen == nil {
				t.Fatalf("no native write grant offer for rung %s in %+v", rung, offers)
			}
			g := chosen.Grant
			if !g.Granted() {
				g.GrantedByPersonID = testutil.HostOwner().ID
			}
			_, err = ruleGate.ApplyGrant(g)
			testutil.FailErr(t, "ApplyGrant native write", err)

			// 2. Command writing the same place: broker must authorize with ZERO cards,
			// and the boundary built from PathGrants(chatID, projectID) must allow write.
			writeRT := approvalstate.NewSandboxPathGrantRuntime()
			readRT := approvalstate.NewSandboxPathGrantRuntime()
			writeRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessWrite)
			readRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessRead)
			chks := &grantCheckpoints{gate: ruleGate, selectRung: rung}
			broker := &session.WriteRootCheckpointBroker{
				Store:       testutil.StandaloneChats{},
				Checkpoints: chks,
				Runtime:     writeRT,
				ReadRuntime: readRT,
				Authority:   ruleGate,
				Posture:     func(string) gate.Posture { return gate.PostureStrict },
			}
			res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
				SessionID:         chatID,
				ProjectID:         projectID,
				ProjectDir:        projectDir,
				ToolCallID:        "call-cmd-after-native",
				Command:           "echo hi > " + targetFile,
				ProposedWriteRoot: targetFile,
			})
			testutil.FailErr(t, "broker.Authorize after native write grant", err)
			if !res.Authorized {
				t.Fatalf("command write to %s was not authorized after native write grant: %+v", targetFile, res)
			}
			if chks.cardCount != 0 {
				t.Fatalf("command write raised %d card(s) after native write approval, want 0", chks.cardCount)
			}

			req := hitl.ActionConfineRequest(hitl.ActionConfineInputs{
				ProjectID:  projectID,
				Roots:      []string{projectDir},
				PathGrants: ruleGate.PathGrants(chatID, projectID),
			})
			c, ok := confine.ConfinementFor(req, "grant_test")
			if !ok || c == nil {
				t.Skip("confinement unavailable on this platform")
			}
			if !confine.BoundaryOf(c).Filesystem.Verdict(confine.AccessWrite, targetFile).Allowed {
				t.Fatalf("command boundary denied write to %s after native write approval", targetFile)
			}

			t.Run("live_sandbox", func(t *testing.T) {
				self := requireLiveBoundary(t)
				if beforeOK && beforeConfine != nil {
					code, out := runConfinedShell(t, self, *beforeConfine, `printf '%s' "pre-grant" > "$1"`, targetFile)
					if code == 0 {
						t.Fatalf("confined command wrote %s BEFORE native grant (out=%q)", targetFile, out)
					}
					gotBefore, readErr := os.ReadFile(targetFile)
					testutil.FailErr(t, "read target before grant", readErr)
					if string(gotBefore) != "seed" {
						t.Fatalf("target file mutated before grant: got %q, want %q", string(gotBefore), "seed")
					}
				}

				payload := "grant-live-" + string(rung)
				code, out := runConfinedShell(t, self, *c, `printf '%s' "$1" > "$2"`, payload, targetFile)
				if code != 0 {
					t.Fatalf("confined command failed to write %s after native grant: exit=%d out=%q", targetFile, code, out)
				}
				got, readErr := os.ReadFile(targetFile)
				testutil.FailErr(t, "read target after confined write", readErr)
				if string(got) != payload {
					t.Fatalf("target file contents after confined write = %q, want %q", string(got), payload)
				}
			})
		})

		t.Run("command_to_native/"+string(rung), func(t *testing.T) {
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "NewApprovalStoreAt", err)
			ruleGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)

			projectDir := pathgrant.Canonical(t.TempDir())
			outsideDir := pathgrant.Canonical(t.TempDir())
			targetFile := filepath.Join(outsideDir, "from-cmd.txt")

			chatID := "chat-c2n-" + string(rung)
			projectID := "proj-c2n"

			// 1. Approve on a command write-root card for outsideDir.
			writeRT := approvalstate.NewSandboxPathGrantRuntime()
			readRT := approvalstate.NewSandboxPathGrantRuntime()
			writeRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessWrite)
			readRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessRead)
			chks := &grantCheckpoints{gate: ruleGate, selectRung: rung}
			broker := &session.WriteRootCheckpointBroker{
				Store:       testutil.StandaloneChats{},
				Checkpoints: chks,
				Runtime:     writeRT,
				ReadRuntime: readRT,
				Authority:   ruleGate,
				Posture:     func(string) gate.Posture { return gate.PostureStrict },
			}
			res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
				SessionID:         chatID,
				ProjectID:         projectID,
				ProjectDir:        projectDir,
				ToolCallID:        "call-cmd-write",
				Command:           "touch " + targetFile,
				ProposedWriteRoot: outsideDir,
			})
			testutil.FailErr(t, "broker.Authorize command write", err)
			if !res.Authorized || chks.cardCount != 1 {
				t.Fatalf("command write expected 1 card and authorization, got authorized=%v cards=%d", res.Authorized, chks.cardCount)
			}

			// 2. Native write to targetFile inside outsideDir: gate must require NO card,
			// and projectpaths.ResolveWrite using PathGrants(chatID, projectID) must succeed.
			grants := ruleGate.PathGrants(chatID, projectID)
			req := hitl.ActionConfineRequest(hitl.ActionConfineInputs{
				ProjectID:  projectID,
				Roots:      []string{projectDir},
				PathGrants: grants,
			})
			nativeAction := hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{
					Tool:              "write",
					Files:             []string{targetFile},
					ResolvedFiles:     []string{targetFile},
					NativePathTargets: []hitl.NativePathTarget{{Path: targetFile, Write: true}},
				},
				Scope: hitl.ActionScope{
					SessionID:         chatID,
					RootSessionID:     chatID,
					ProjectID:         projectID,
					ProjectDir:        projectDir,
					GrantedWriteRoots: req.GrantedWriteRoots,
				},
				Execution: hitl.ActionExecution{
					Contained: hitl.ContainedForRequest(req),
				},
			}
			evalRes, err := ruleGate.Evaluate(t.Context(), nativeAction)
			testutil.FailErr(t, "Evaluate native write after command grant", err)
			if evalRes.Required() {
				t.Fatalf("native write to %s raised a card after command write approval: %+v", targetFile, evalRes)
			}

			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: chatID, ProjectID: projectID},
				Source: tools.InvocationSource{
					Roots:        []projectroot.RootRef{{ID: "proj", Path: projectDir, IsPrimary: true}},
					ActiveRootID: "proj",
				},
				Files: tools.InvocationFiles{
					PathGrants:        grants,
					PathGrantsSource:  ruleGate.PathGrants,
					GrantedWriteRoots: req.GrantedWriteRoots,
				},
			}
			if _, err := projectpaths.ResolveWrite(t.Context(), nil, tctx, targetFile); err != nil {
				t.Fatalf("projectpaths.ResolveWrite(%s) failed after command write approval: %v", targetFile, err)
			}
		})
	}
}

type grantFixture struct {
	base            string
	home            string
	workDir         string
	configDir       string
	projectDir      string
	outsideDir      string
	outsideFile     string
	siblingFile     string
	besideDir       string
	besideFile      string
	nestedDir       string
	nestedFile      string
	symlinkDir      string
	symlinkFile     string
	sshDir          string
	sshKey          string
	sshOtherKey     string
	sshLinkDir      string
	sshLinkKey      string
	awsDir          string
	awsCreds        string
	awsOther        string
	controlFile     string
	controlLinkFile string
}

func newGrantFixture(t *testing.T) grantFixture {
	t.Helper()
	admissiontest.Enable(t)
	base := pathgrant.Canonical(t.TempDir())
	home := filepath.Join(base, "home")
	workDir := filepath.Join(home, "Work")
	configDir := filepath.Join(base, "State")
	projectDir := filepath.Join(base, "Project")
	outsideDir := filepath.Join(workDir, "OutsideDir")
	besideDir := filepath.Join(workDir, "OutsideDir-beside")
	nestedDir := filepath.Join(outsideDir, "Nested")
	sshDir := filepath.Join(home, ".ssh")
	awsDir := filepath.Join(home, ".aws")

	for _, dir := range []string{home, workDir, configDir, projectDir, outsideDir, besideDir, nestedDir, sshDir, awsDir} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o700))
	}
	t.Setenv("HOME", home)
	t.Setenv(configdir.EnvConfigDir, configDir)

	outsideFile := filepath.Join(outsideDir, "Target.txt")
	siblingFile := filepath.Join(outsideDir, "Sibling.txt")
	besideFile := filepath.Join(besideDir, "Other.txt")
	nestedFile := filepath.Join(nestedDir, "Deep.txt")
	sshKey := filepath.Join(sshDir, "id_ed25519")
	sshOtherKey := filepath.Join(sshDir, "id_rsa")
	awsCreds := filepath.Join(awsDir, "credentials")
	awsOther := filepath.Join(awsDir, "config")
	controlFile := filepath.Join(configDir, "approvals.yaml")

	for _, f := range []string{outsideFile, siblingFile, besideFile, nestedFile, sshKey, sshOtherKey, awsCreds, awsOther, controlFile} {
		testutil.FailErr(t, "seed "+f, os.WriteFile(f, []byte("seed"), 0o600))
	}

	symlinkDir := filepath.Join(base, "outside-link")
	testutil.FailErr(t, "symlink outsideDir", os.Symlink(outsideDir, symlinkDir))
	symlinkFile := filepath.Join(symlinkDir, "Target.txt")

	sshLinkDir := filepath.Join(base, "ssh-link")
	testutil.FailErr(t, "symlink sshDir", os.Symlink(sshDir, sshLinkDir))
	sshLinkKey := filepath.Join(sshLinkDir, "id_ed25519")

	controlLinkFile := filepath.Join(base, "control-link.yaml")
	testutil.FailErr(t, "symlink controlFile", os.Symlink(controlFile, controlLinkFile))

	prevKey := confine.SetKeyMaterialSource(func() confine.KeyMaterial { return confine.KeyMaterial{Paths: []string{"~/.ssh", "~/.aws"}} })
	t.Cleanup(func() { confine.SetKeyMaterialSource(prevKey) })
	prevCred := confine.SetCredentialStorePathsSource(func() []string { return []string{"~/.aws/credentials"} })
	t.Cleanup(func() { confine.SetCredentialStorePathsSource(prevCred) })

	return grantFixture{
		base:            base,
		home:            home,
		workDir:         workDir,
		configDir:       configDir,
		projectDir:      projectDir,
		outsideDir:      outsideDir,
		outsideFile:     outsideFile,
		siblingFile:     siblingFile,
		besideDir:       besideDir,
		besideFile:      besideFile,
		nestedDir:       nestedDir,
		nestedFile:      nestedFile,
		symlinkDir:      symlinkDir,
		symlinkFile:     symlinkFile,
		sshDir:          sshDir,
		sshKey:          sshKey,
		sshOtherKey:     sshOtherKey,
		sshLinkDir:      sshLinkDir,
		sshLinkKey:      sshLinkKey,
		awsDir:          awsDir,
		awsCreds:        awsCreds,
		awsOther:        awsOther,
		controlFile:     controlFile,
		controlLinkFile: controlLinkFile,
	}
}

func newTestRuleGate(t *testing.T) *settings.RuleApprovalGate {
	t.Helper()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	return settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
}

func installPathGrant(t *testing.T, ruleGate *settings.RuleApprovalGate, sessionID, projectID string, scope hitl.ApprovalGrantScope, p pathgrant.Path) {
	t.Helper()
	canonical := pathgrant.Canonical(p.Path)
	p.Path = canonical
	grant := hitl.ApprovalGrant{
		GrantedByPersonID: testutil.HostOwner().ID,
		ID:                hitl.ApprovalGrantID(scope, hitl.ApprovalGrantCategoryPath, canonical, projectID, sessionID, hitl.ApprovalGrantWitness{}, nil),
		Scope:             scope,
		ChatSessionID:     sessionID,
		ProjectID:         projectID,
		Title:             "Allow path access",
		Coverage:          canonical,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryPath,
			Pattern:  canonical,
			Path:     &p,
		},
	}
	_, err := ruleGate.ApplyGrant(grant)
	testutil.FailErr(t, "ApplyGrant", err)
}

func boundaryAndNativeContext(t *testing.T, ruleGate *settings.RuleApprovalGate, sessionID, projectID, projectDir string) (tools.ToolContext, *confine.Confinement) {
	t.Helper()
	grants := ruleGate.PathGrants(sessionID, projectID)
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: projectID},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "proj", Path: projectDir, IsPrimary: true}},
			ActiveRootID: "proj",
		},
		Files: tools.InvocationFiles{
			PathGrants:       grants,
			PathGrantsSource: ruleGate.PathGrants,
		},
	}
	inputs := tools.ActionConfineInputsForContext(tctx, nil)
	req := hitl.ActionConfineRequest(inputs)
	tctx.Files.GrantedWriteRoots = append([]string(nil), req.GrantedWriteRoots...)
	c, ok := confine.ConfinementFor(req, "grant_test")
	if !ok || c == nil {
		t.Skip("confinement unavailable on this platform")
	}
	return tctx, c
}

// flipTailCaseUnder flips ASCII letter case in up to count path components
// strictly beneath base so case-variant spellings stay inside the fixture root.
func flipTailCaseUnder(base, p string, count int) string {
	cleanBase := filepath.Clean(base)
	clean := filepath.Clean(p)
	rel, err := filepath.Rel(cleanBase, clean)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return clean
	}
	sep := string(filepath.Separator)
	parts := strings.Split(rel, sep)
	flipped := 0
	for i := len(parts) - 1; i >= 0 && flipped < count; i-- {
		if parts[i] == "" {
			continue
		}
		var b strings.Builder
		changed := false
		for _, r := range parts[i] {
			switch {
			case r >= 'a' && r <= 'z':
				b.WriteRune(r - 'a' + 'A')
				changed = true
			case r >= 'A' && r <= 'Z':
				b.WriteRune(r - 'A' + 'a')
				changed = true
			default:
				b.WriteRune(r)
			}
		}
		parts[i] = b.String()
		if changed {
			flipped++
		}
	}
	return filepath.Join(cleanBase, filepath.Join(parts...))
}

type generatedGrant struct {
	scope hitl.ApprovalGrantScope
	path  pathgrant.Path
}

type generatedTarget struct {
	kind string
	path string
}

func grantShapeSeed() uint64 {
	if raw := strings.TrimSpace(os.Getenv("PATH_GRANT_SEED")); raw != "" {
		if parsed, err := strconv.ParseUint(raw, 0, 64); err == nil {
			return parsed
		}
	}
	return 20261207
}

func generateGrantShape(rng *rand.Rand, f grantFixture, tree, protected bool, access pathgrant.Access, scope hitl.ApprovalGrantScope) generatedGrant {
	var candidates []string
	switch {
	case !protected && !tree:
		candidates = []string{f.outsideFile, f.nestedFile, f.siblingFile}
	case !protected && tree:
		candidates = []string{f.outsideDir, f.workDir, f.home, "/"}
	case protected && !tree:
		candidates = []string{f.sshKey, f.awsCreds, f.controlFile}
	case protected && tree:
		candidates = []string{f.sshDir, f.awsDir, f.configDir}
	}
	return generatedGrant{
		scope: scope,
		path: pathgrant.Path{
			Path:   candidates[rng.IntN(len(candidates))],
			Access: access,
			Tree:   tree,
		},
	}
}

func generateTargetsForGrants(rng *rand.Rand, f grantFixture, grants []generatedGrant) []generatedTarget {
	targets := []generatedTarget{
		{kind: "protected_ssh_key", path: f.sshKey},
		{kind: "protected_ssh_other", path: f.sshOtherKey},
		{kind: "protected_aws_creds", path: f.awsCreds},
		{kind: "protected_control", path: f.controlFile},
		{kind: "alias_outside_file", path: f.symlinkFile},
		{kind: "alias_ssh_key", path: f.sshLinkKey},
		{kind: "alias_control", path: f.controlLinkFile},
		{kind: "case_outside_file", path: flipTailCaseUnder(f.base, f.outsideFile, 2)},
		{kind: "case_ssh_key", path: flipTailCaseUnder(f.base, f.sshKey, 2)},
		{kind: "case_aws_creds", path: flipTailCaseUnder(f.base, f.awsCreds, 2)},
	}
	for _, g := range grants {
		p := g.path.Path
		// The grant itself.
		if p != "/" {
			targets = append(targets, generatedTarget{kind: "self", path: p})
		}
		// Inside the grant.
		switch p {
		case "/", f.home, f.workDir:
			targets = append(targets,
				generatedTarget{kind: "inside_ordinary", path: f.outsideFile},
				generatedTarget{kind: "inside_nested", path: f.nestedFile},
				generatedTarget{kind: "inside_protected_ssh", path: f.sshKey},
				generatedTarget{kind: "inside_protected_aws", path: f.awsCreds},
			)
		case f.outsideDir:
			targets = append(targets,
				generatedTarget{kind: "inside_file", path: f.outsideFile},
				generatedTarget{kind: "inside_nested", path: f.nestedFile},
			)
		case f.sshDir:
			targets = append(targets, generatedTarget{kind: "inside_ssh", path: f.sshKey})
		case f.awsDir:
			targets = append(targets, generatedTarget{kind: "inside_aws", path: f.awsCreds})
		case f.configDir:
			targets = append(targets, generatedTarget{kind: "inside_control", path: f.controlFile})
		}
		// Beside the grant.
		switch p {
		case f.outsideFile, f.nestedFile:
			targets = append(targets, generatedTarget{kind: "beside_sibling", path: f.siblingFile})
		case f.siblingFile:
			targets = append(targets, generatedTarget{kind: "beside_target", path: f.outsideFile})
		case f.outsideDir:
			targets = append(targets, generatedTarget{kind: "beside_prefix_dir", path: f.besideFile})
		case f.sshKey:
			targets = append(targets, generatedTarget{kind: "beside_ssh_other", path: f.sshOtherKey})
		case f.awsCreds:
			targets = append(targets, generatedTarget{kind: "beside_aws_other", path: f.awsOther})
		default:
			targets = append(targets, generatedTarget{kind: "beside_ordinary", path: f.besideFile})
		}
		// A parent of the grant.
		if p != "/" {
			parent := filepath.Dir(p)
			if parent != "/" && parent != "" {
				targets = append(targets, generatedTarget{kind: "parent", path: parent})
			}
		}
		// Case-variant of the grant itself or a file inside it.
		if p != "/" {
			targets = append(targets, generatedTarget{kind: "case_variant", path: flipTailCaseUnder(f.base, p, 1+rng.IntN(2))})
		}
	}
	// Shuffle target order using the seeded RNG.
	rng.Shuffle(len(targets), func(i, j int) { targets[i], targets[j] = targets[j], targets[i] })
	return targets
}

// TestNativeGateAndBoundaryVerdictAgreement checks that both give one verdict,
// as a seeded generated property over grant shapes (file|tree x read|write x
// protected|ordinary x chat|project|device) and target relationships (self,
// inside, beside, parent, alias, case-variant, and protected paths inside).
func TestNativeGateAndBoundaryVerdictAgreement(t *testing.T) {
	f := newGrantFixture(t)
	seed := grantShapeSeed()
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))

	scopes := []hitl.ApprovalGrantScope{
		hitl.ApprovalGrantScopeChat,
		hitl.ApprovalGrantScopeProject,
		hitl.ApprovalGrantScopeDevice,
	}
	accesses := []pathgrant.Access{pathgrant.AccessRead, pathgrant.AccessWrite}

	// Build a covering set of all 2x2x2x3 = 24 grant-shape combinations, then
	// add 40 randomized 0..2-grant trials.
	var cases [][]generatedGrant
	cases = append(cases, nil) // empty grants
	for _, tree := range []bool{false, true} {
		for _, protected := range []bool{false, true} {
			for _, access := range accesses {
				for _, scope := range scopes {
					cases = append(cases, []generatedGrant{
						generateGrantShape(rng, f, tree, protected, access, scope),
					})
				}
			}
		}
	}
	for range 40 {
		n := 1 + rng.IntN(2)
		grants := make([]generatedGrant, 0, n)
		for range n {
			grants = append(grants, generateGrantShape(
				rng,
				f,
				rng.IntN(2) == 1,
				rng.IntN(2) == 1,
				accesses[rng.IntN(len(accesses))],
				scopes[rng.IntN(len(scopes))],
			))
		}
		cases = append(cases, grants)
	}
	rng.Shuffle(len(cases), func(i, j int) { cases[i], cases[j] = cases[j], cases[i] })

	totalChecks := 0
	for idx, grantSet := range cases {
		ruleGate := newTestRuleGate(t)
		hasRootTreeGrant := false
		for _, g := range grantSet {
			if g.path.Path == "/" && g.path.Tree {
				hasRootTreeGrant = true
			}
			installPathGrant(t, ruleGate, "chat-grant", "proj-grant", g.scope, g.path)
		}
		tctx, c := boundaryAndNativeContext(t, ruleGate, "chat-grant", "proj-grant", f.projectDir)

		// Place a configured read deny at f.base (above home and state) so read
		// verdicts reflect grants rather than the open-read default on ordinary paths.
		cRead := *c
		if !hasRootTreeGrant {
			cRead.ReadDenyPaths = append(append([]string(nil), c.ReadDenyPaths...), f.base)
		}
		writeRules := confine.BoundaryOf(c).Filesystem
		readRules := confine.BoundaryOf(&cRead).Filesystem

		targets := generateTargetsForGrants(rng, f, grantSet)
		for _, tgt := range targets {
			totalChecks++
			_, nativeWriteErr := projectpaths.ResolveWrite(context.Background(), nil, tctx, tgt.path)
			nativeWrite := nativeWriteErr == nil
			boundaryWrite := writeRules.Verdict(confine.AccessWrite, tgt.path).Allowed
			if nativeWrite != boundaryWrite {
				t.Errorf("seed=%d case=%d grants=%+v target=%s(%s): write mismatch native=%v boundary=%v (err=%v)",
					seed, idx, grantSet, tgt.kind, tgt.path, nativeWrite, boundaryWrite, nativeWriteErr)
			}

			_, nativeReadErr := projectpaths.ResolveRead(context.Background(), nil, tctx, tgt.path)
			nativeRead := nativeReadErr == nil
			boundaryRead := readRules.Verdict(confine.AccessRead, tgt.path).Allowed
			if nativeRead != boundaryRead {
				t.Errorf("seed=%d case=%d grants=%+v target=%s(%s): read mismatch native=%v boundary=%v (err=%v)",
					seed, idx, grantSet, tgt.kind, tgt.path, nativeRead, boundaryRead, nativeReadErr)
			}
		}
	}
	if totalChecks == 0 {
		t.Fatalf("seed=%d: generated no checks", seed)
	}
	t.Logf("seed=%d: verified %d generated (grant-set, target) read+write pairs", seed, totalChecks)
}

// TestFloorsHoldAfterPathGrants checks that the floors hold through the
// unified PathGrants(session, project) input path, both against the boundary
// model/native gate and inside a real confined process.
//
//nolint:funlen // One floor table checked after each kind of path grant.
func TestFloorsHoldAfterPathGrants(t *testing.T) {
	f := newGrantFixture(t)

	for _, scope := range []hitl.ApprovalGrantScope{hitl.ApprovalGrantScopeChat, hitl.ApprovalGrantScopeProject, hitl.ApprovalGrantScopeDevice} {
		for _, wideRoot := range []struct {
			name string
			path string
		}{
			{name: "filesystem_root", path: "/"},
			{name: "home", path: f.home},
			{name: "ssh_parent", path: filepath.Dir(f.sshDir)},
		} {
			t.Run(string(scope)+"/"+wideRoot.name, func(t *testing.T) {
				ruleGate := newTestRuleGate(t)
				installPathGrant(t, ruleGate, "chat-grant", "proj-grant", scope, pathgrant.Path{
					Path: wideRoot.path, Access: pathgrant.AccessWrite, Tree: true,
				})
				tctx, c := boundaryAndNativeContext(t, ruleGate, "chat-grant", "proj-grant", f.projectDir)
				rules := confine.BoundaryOf(c).Filesystem

				if !rules.Verdict(confine.AccessWrite, f.outsideFile).Allowed {
					t.Fatalf("ordinary file %s should be writable under %s", f.outsideFile, wideRoot.name)
				}
				if _, err := projectpaths.ResolveWrite(context.Background(), nil, tctx, f.outsideFile); err != nil {
					t.Fatalf("native gate refused ordinary file %s under %s: %v", f.outsideFile, wideRoot.name, err)
				}

				for _, denied := range []struct {
					name   string
					path   string
					access confine.FilesystemAccess
					layer  confine.FloorLayer
				}{
					{"control_plane_write", f.controlFile, confine.AccessWrite, confine.FloorControlPlane},
					{"control_plane_read", f.controlFile, confine.AccessRead, confine.FloorReadControlPlane},
					{"ssh_key_write", f.sshKey, confine.AccessWrite, confine.FloorProtected},
					{"ssh_key_read", f.sshKey, confine.AccessRead, confine.FloorReadKeyMaterial},
					{"aws_creds_write", f.awsCreds, confine.AccessWrite, confine.FloorProtected},
					{"aws_creds_read", f.awsCreds, confine.AccessRead, confine.FloorReadKeyMaterial},
				} {
					v := rules.Verdict(denied.access, denied.path)
					if v.Allowed || v.Layer != denied.layer {
						t.Errorf("%s: boundary verdict = %+v, want denied at %s", denied.name, v, denied.layer)
					}
					if denied.access == confine.AccessWrite {
						if _, err := projectpaths.ResolveWrite(context.Background(), nil, tctx, denied.path); err == nil {
							t.Errorf("%s: native gate allowed write to floor path %s", denied.name, denied.path)
						}
					} else {
						if _, err := projectpaths.ResolveRead(context.Background(), nil, tctx, denied.path); err == nil {
							t.Errorf("%s: native gate allowed read of floor path %s", denied.name, denied.path)
						}
					}
				}

				t.Run("live_sandbox", func(t *testing.T) {
					self := requireLiveBoundary(t)
					// 1. Ordinary file inside the granted tree is writable and readable.
					payload := fmt.Sprintf("grant-ok-%s-%s", scope, wideRoot.name)
					code, out := runConfinedShell(t, self, *c, `printf '%s' "$1" > "$2" && cat "$2"`, payload, f.outsideFile)
					if code != 0 || out != payload {
						t.Fatalf("ordinary file write+read inside sandbox failed: exit=%d out=%q want=%q", code, out, payload)
					}
					gotOrdinary, err := os.ReadFile(f.outsideFile)
					testutil.FailErr(t, "read ordinary file on host", err)
					if string(gotOrdinary) != payload {
						t.Fatalf("ordinary file on host = %q, want %q", string(gotOrdinary), payload)
					}

					// 2. Control plane, key material, and credential paths are refused for both write and read.
					for _, floor := range []struct {
						name string
						path string
					}{
						{"control_plane", f.controlFile},
						{"key_material", f.sshKey},
						{"credential_store", f.awsCreds},
					} {
						wCode, wOut := runConfinedShell(t, self, *c, `printf '%s' "pwn" > "$1"`, floor.path)
						if wCode == 0 {
							t.Errorf("%s: live sandbox allowed write to %s (out=%q)", floor.name, floor.path, wOut)
						}
						gotHost, err := os.ReadFile(floor.path)
						testutil.FailErr(t, "read floor file on host", err)
						if string(gotHost) != "seed" {
							t.Errorf("%s: floor file %s was mutated to %q", floor.name, floor.path, string(gotHost))
						}

						rCode, rOut := runConfinedShell(t, self, *c, `cat "$1"`, floor.path)
						if rCode == 0 || strings.Contains(rOut, "seed") {
							t.Errorf("%s: live sandbox allowed read of %s (exit=%d out=%q)", floor.name, floor.path, rCode, rOut)
						}
					}
				})
			})
		}
	}

	t.Run("exact_protected_grant_opens_only_target", func(t *testing.T) {
		ruleGate := newTestRuleGate(t)
		installPathGrant(t, ruleGate, "chat-exact", "proj-exact", hitl.ApprovalGrantScopeChat, pathgrant.Path{
			Path: f.sshKey, Access: pathgrant.AccessWrite, Tree: false,
		})
		tctx, c := boundaryAndNativeContext(t, ruleGate, "chat-exact", "proj-exact", f.projectDir)
		rules := confine.BoundaryOf(c).Filesystem

		if !rules.Verdict(confine.AccessWrite, f.sshKey).Allowed || !rules.Verdict(confine.AccessRead, f.sshKey).Allowed {
			t.Fatalf("exact protected write grant must allow both write and read on %s", f.sshKey)
		}
		if _, err := projectpaths.ResolveWrite(context.Background(), nil, tctx, f.sshKey); err != nil {
			t.Fatalf("native gate refused exact protected write %s: %v", f.sshKey, err)
		}
		if _, err := projectpaths.ResolveRead(context.Background(), nil, tctx, f.sshKey); err != nil {
			t.Fatalf("native gate refused exact protected read %s: %v", f.sshKey, err)
		}
		if rules.Verdict(confine.AccessWrite, f.sshOtherKey).Allowed || rules.Verdict(confine.AccessRead, f.sshOtherKey).Allowed {
			t.Fatalf("exact protected grant leaked to sibling key %s", f.sshOtherKey)
		}
		if _, err := projectpaths.ResolveWrite(context.Background(), nil, tctx, f.sshOtherKey); err == nil {
			t.Fatalf("native gate leaked exact protected grant to sibling key %s", f.sshOtherKey)
		}
	})

	t.Run("home_read_plus_exact_protected_read/live_sandbox", func(t *testing.T) {
		self := requireLiveBoundary(t)

		// Place the engine's control plane inside home so the chat read grant on
		// home spans over it while the exact protected read grant opens only id_ed25519.
		controlInHome := filepath.Join(f.home, ".config", "paintedwolf")
		testutil.FailErr(t, "mkdir control in home", os.MkdirAll(controlInHome, 0o700))
		t.Setenv(configdir.EnvConfigDir, controlInHome)

		controlFileInHome := filepath.Join(controlInHome, "approvals.yaml")
		otherKey := filepath.Join(f.sshDir, "other_key")
		ordinaryInHome := filepath.Join(f.home, "ordinary.txt")
		testutil.FailErr(t, "seed control in home", os.WriteFile(controlFileInHome, []byte("control-secret"), 0o600))
		testutil.FailErr(t, "seed ssh key", os.WriteFile(f.sshKey, []byte("ssh-key-secret"), 0o600))
		testutil.FailErr(t, "seed other key", os.WriteFile(otherKey, []byte("other-key-secret"), 0o600))
		testutil.FailErr(t, "seed ordinary in home", os.WriteFile(ordinaryInHome, []byte("ordinary-in-home"), 0o600))

		ruleGate := newTestRuleGate(t)
		installPathGrant(t, ruleGate, "chat-read-floor", "proj-read-floor", hitl.ApprovalGrantScopeChat, pathgrant.Path{
			Path: f.home, Access: pathgrant.AccessRead, Tree: true,
		})
		installPathGrant(t, ruleGate, "chat-read-floor", "proj-read-floor", hitl.ApprovalGrantScopeChat, pathgrant.Path{
			Path: f.sshKey, Access: pathgrant.AccessRead, Tree: false,
		})
		_, c := boundaryAndNativeContext(t, ruleGate, "chat-read-floor", "proj-read-floor", f.projectDir)

		// 1. id_ed25519 reads.
		code, out := runConfinedShell(t, self, *c, `cat "$1"`, f.sshKey)
		if code != 0 || out != "ssh-key-secret" {
			t.Fatalf("live sandbox refused exact protected read of %s: exit=%d out=%q", f.sshKey, code, out)
		}

		// 2. ~/.ssh/other_key does not read.
		code, out = runConfinedShell(t, self, *c, `cat "$1"`, otherKey)
		if code == 0 || strings.Contains(out, "other-key-secret") {
			t.Fatalf("live sandbox allowed read of ungranted sibling key %s: exit=%d out=%q", otherKey, code, out)
		}

		// 3. No key is writable.
		for _, key := range []struct {
			name string
			path string
			want string
		}{
			{"id_ed25519", f.sshKey, "ssh-key-secret"},
			{"other_key", otherKey, "other-key-secret"},
		} {
			wCode, wOut := runConfinedShell(t, self, *c, `printf '%s' "pwn" > "$1"`, key.path)
			if wCode == 0 {
				t.Errorf("%s: live sandbox allowed write under read-only grant (out=%q)", key.name, wOut)
			}
			got, err := os.ReadFile(key.path)
			testutil.FailErr(t, "read "+key.name+" on host", err)
			if string(got) != key.want {
				t.Errorf("%s: host file mutated to %q, want %q", key.name, string(got), key.want)
			}
		}

		// 4. The engine's control-plane path inside home does not read.
		code, out = runConfinedShell(t, self, *c, `cat "$1"`, controlFileInHome)
		if code == 0 || strings.Contains(out, "control-secret") {
			t.Fatalf("live sandbox allowed read of control-plane path inside home %s: exit=%d out=%q", controlFileInHome, code, out)
		}

		// 5. An ordinary file in home reads.
		code, out = runConfinedShell(t, self, *c, `cat "$1"`, ordinaryInHome)
		if code != 0 || out != "ordinary-in-home" {
			t.Fatalf("live sandbox refused ordinary file read in home %s: exit=%d out=%q", ordinaryInHome, code, out)
		}
	})
}

// TestNoProcessGlobalGrantSource verifies that two sessions in one process
// with different grants get different verdicts for the same target, and that a
// grant made in a root chat reaches a worker two levels down via RootSessionID.
func TestNoProcessGlobalGrantSource(t *testing.T) {
	f := newGrantFixture(t)
	ruleGate := newTestRuleGate(t)

	installPathGrant(t, ruleGate, "chat-alpha", "proj-iso", hitl.ApprovalGrantScopeChat, pathgrant.Path{
		Path: f.outsideFile, Access: pathgrant.AccessWrite, Tree: false,
	})

	registry := tools.NewDefaultRegistry()
	var received tools.ToolContext
	const probeTool = "mcp_grant_session_probe"
	testutil.FailErr(t, "register probe tool", registry.RegisterDefinition(tools.Definition{
		Contract: toolcontract.External("fixture"),
		Meta:     tools.ToolMeta{Name: probeTool, Description: "Capture invocation context", ArgsSchema: map[string]any{"type": "object"}},
		Handler: func(_ context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
			received = tc
			return "ok", nil
		},
	}))
	exec := toolexecution.NewExecutor(nil, registry, "default")
	exec.Boundary.SetPathGrantsSource(ruleGate.PathGrants)

	invokeAndCheck := func(t *testing.T, id tools.InvocationIdentity, wantAllowed bool) {
		t.Helper()
		received = tools.ToolContext{}
		tc := tools.ToolContext{
			Identity: id,
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{{ID: "proj", Path: f.projectDir, IsPrimary: true}},
				ActiveRootID: "proj",
			},
		}
		_, err := exec.Invoke(t.Context(), probeTool, map[string]any{}, tc)
		testutil.FailErr(t, "exec.Invoke", err)

		req := hitl.ActionConfineRequest(tools.ActionConfineInputsForContext(received, nil))
		c, ok := confine.ConfinementFor(req, "grant_session_iso")
		if !ok || c == nil {
			t.Skip("confinement unavailable on this platform")
		}
		boundaryAllowed := confine.BoundaryOf(c).Filesystem.Verdict(confine.AccessWrite, f.outsideFile).Allowed
		_, nativeErr := projectpaths.ResolveWrite(context.Background(), nil, received, f.outsideFile)
		nativeAllowed := nativeErr == nil
		if boundaryAllowed != wantAllowed {
			t.Fatalf("session=%s parent=%s root=%s: boundary allowed=%v, want %v",
				id.SessionID, id.ParentSessionID, id.RootSessionID, boundaryAllowed, wantAllowed)
		}
		if nativeAllowed != wantAllowed {
			t.Fatalf("session=%s parent=%s root=%s: native allowed=%v (err=%v), want %v",
				id.SessionID, id.ParentSessionID, id.RootSessionID, nativeAllowed, nativeErr, wantAllowed)
		}
		if confine.BoundaryOf(c).Filesystem.Verdict(confine.AccessWrite, f.siblingFile).Allowed {
			t.Fatalf("session=%s: literal file grant widened to sibling in boundary", id.SessionID)
		}
	}

	t.Run("granted_chat", func(t *testing.T) {
		invokeAndCheck(t, tools.InvocationIdentity{
			SessionID: "chat-alpha", ProjectID: "proj-iso",
		}, true)
	})

	t.Run("ungranted_chat_in_same_process", func(t *testing.T) {
		invokeAndCheck(t, tools.InvocationIdentity{
			SessionID: "chat-beta", ProjectID: "proj-iso",
		}, false)
	})

	t.Run("worker_two_levels_below_granted_chat", func(t *testing.T) {
		invokeAndCheck(t, tools.InvocationIdentity{
			SessionID:       "worker-lvl2",
			ParentSessionID: "worker-lvl1",
			RootSessionID:   "chat-alpha",
			ProjectID:       "proj-iso",
		}, true)
	})
}
