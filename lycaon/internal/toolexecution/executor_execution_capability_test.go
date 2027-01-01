package toolexecution_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestExecutionCapabilityAsksBeforeSpawnAndConsumesOnce(t *testing.T) {
	for _, requested := range [][]string{
		{"process_control"}, {"credential_store"}, {"host_execution"},
		{"process_control", "credential_store"},
		{"credential_store", "host_execution", "process_control"},
	} {
		t.Run(strings.Join(requested, "+"), func(t *testing.T) {
			axes := requested
			request := map[string]any{}
			for _, key := range requested {
				request[key] = true
			}
			host := slices.Contains(requested, "host_execution")
			if host {
				axes = []string{"host_execution"}
			} else {
				testutil.RequireConfinement(t, confine.Available())
			}
			admissiontest.Enable(t)
			stageApprovals(t, settings.ApprovalEffectAsk)
			root := t.TempDir()
			branch := t.TempDir()
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create approval store", err)
			gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
			registry := tools.NewDefaultRegistry()
			entered := make(chan struct{}, 16)
			testutil.FailErr(t, "register command", registry.Register("command", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
				entered <- struct{}{}
				req, reject := tools.ConfineRequestForSpawn(ctx, tc, nil)
				if reject != nil {
					return "", reject
				}
				if req.HostExecution != host || req.ProcessControl != slices.Contains(axes, "process_control") || req.CredentialStore != slices.Contains(axes, "credential_store") {
					t.Errorf("incorrect launch request: %+v", req)
				}
				if len(req.Roots) != 1 || req.Roots[0] != branch {
					t.Errorf("reviewed launch did not use worker branch: %+v", req.Roots)
				}
				if _, reject = tools.ConfineRequestForSpawn(ctx, tc, nil); reject == nil {
					t.Error("launch permit was reusable")
				}
				return "done", nil
			}))
			executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate), registry, "implement")
			manager := &asyncHITL{requested: make(chan struct{}, 4)}
			executor.Approvals.SetCheckpointManager(t.Context(), manager, gate)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			tc := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "worker", SessionID: "task", ToolCallID: "call", Agent: "implement"}, Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root", WorkerCoord: executionWorkerBranch{root: branch}}}
			go func() {
				_, err := executor.Invoke(ctx, "command", map[string]any{"command": "sudo -n /usr/bin/id", "capability_request": request}, tc)
				done <- err
			}()

			select {
			case <-manager.requested:
			case err := <-done:
				t.Fatalf("returned without approval: %v", err)
			case <-ctx.Done():
				t.Fatal("approval not requested")
			}
			select {
			case <-entered:
				t.Fatal("handler entered before approval")
			default:
			}
			plan, err := hitl.CompileCheckpointApprovalPlan(manager.request)
			testutil.FailErr(t, "compile standard approval", err)
			want := hitl.ApprovalSubjectKind(axes[0])
			if len(axes) > 1 {
				want = hitl.ApprovalSubjectActionSet
			}
			if plan.Subject.Kind != want || len(plan.Subject.Targets) != len(axes) {
				t.Fatalf("subject: %+v, want %s with %v", plan.Subject, want, axes)
			}
			for i, axis := range axes {
				if string(plan.Subject.Targets[i].Kind) != axis {
					t.Fatalf("target %d: %+v, want %s", i, plan.Subject.Targets[i], axis)
				}
			}
			manager.approve()
			testutil.FailErr(t, "run approved invocation", <-done)
			if len(manager.requested) != 0 {
				t.Fatal("duplicate approval")
			}
			installed := 0
			for _, option := range plan.Options {
				if option.ID != plan.RecommendedOptionID {
					continue
				}
				for _, delta := range option.Authority {
					if delta.Grant != nil && delta.Grant.Predicate.Category == hitl.ApprovalGrantCategoryExecutionCapability {
						_, err := gate.ApplyGrant(*delta.Grant)
						testutil.FailErr(t, "install approved task permission", err)
						installed++
					}
				}
			}
			if installed != len(axes) {
				t.Fatalf("primary option offered %d task permissions, want %d", installed, len(axes))
			}
			for i := range 15 {
				tc.Identity.ToolCallID = fmt.Sprintf("next-%d", i)
				_, err := executor.Invoke(ctx, "command", map[string]any{"command": fmt.Sprintf("sudo -n /usr/bin/printf %d", i), "capability_request": request}, tc)
				testutil.FailErr(t, "run different command under task permission", err)
			}
			if len(manager.requested) != 0 {
				t.Fatal("task permission asked again for different commands")
			}

		})
	}
}

type executionWorkerBranch struct {
	tools.WorkerWriteCoordinator
	root string
}

func (executionWorkerBranch) EndWorkerCall(context.Context, tools.ToolContext) {}

func (b executionWorkerBranch) EnsureBranch(_ context.Context, tc tools.ToolContext) (tools.ToolContext, error) {
	tc.Source.WorkerBranchRoot = b.root
	return tc, nil
}

// Globs expand once, in the worker branch the call runs on, before the
// capability card; the card and the handler read the same argv.
func TestCapabilityCardAndExecutionShareTheBranchExpandedArgv(t *testing.T) {
	stageApprovals(t, settings.ApprovalEffectAsk)
	root, branch := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "write primary file", os.WriteFile(filepath.Join(root, "primary.txt"), nil, 0o600))
	for _, name := range []string{"a.txt", "b.txt"} {
		testutil.FailErr(t, "write branch file", os.WriteFile(filepath.Join(branch, name), nil, 0o600))
	}
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create approval store", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	registry := catalogOperationRegistry(t, "command")
	ran := make(chan string, 1)
	testutil.FailErr(t, "register command", registry.Register("command", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		if _, reject := tools.ConfineRequestForSpawn(ctx, tc, nil); reject != nil {
			return "", reject
		}
		command, _ := args["command"].(string)
		ran <- command
		return "done", nil
	}))
	executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate), registry, "implement")
	manager := &asyncHITL{requested: make(chan struct{}, 4)}
	executor.Approvals.SetCheckpointManager(t.Context(), manager, gate)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "worker", SessionID: "task", ToolCallID: "call", Agent: "implement"}, Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root", WorkerCoord: executionWorkerBranch{root: branch}}}
	done := make(chan error, 1)
	go func() {
		_, err := executor.Invoke(ctx, "command", map[string]any{"command": "ls *.txt", "capability_request": map[string]any{"host_execution": true}}, tc)
		done <- err
	}()

	select {
	case <-manager.requested:
	case err := <-done:
		t.Fatalf("returned without approval: %v", err)
	case <-ctx.Done():
		t.Fatal("approval not requested")
	}
	card, err := json.Marshal(manager.request)
	testutil.FailErr(t, "encode card", err)
	if !strings.Contains(string(card), "ls a.txt b.txt") || strings.Contains(string(card), "primary.txt") {
		t.Fatalf("capability card does not state the branch-expanded argv: %s", card)
	}
	manager.approve()
	testutil.FailErr(t, "run approved invocation", <-done)
	if got := <-ran; got != "ls a.txt b.txt" {
		t.Fatalf("executed command = %q, want the argv the card stated", got)
	}
}

// In every posture, a capability's standing says what a command requesting it
// then meets: a question, silent admission, or refusal.
func TestCapabilityStandingsMatchTheInvocation(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	requests := []struct {
		field string
		value any
	}{{"process_control", true}, {"credential_store", true}, {"host_execution", true}, {"direct_ip", map[string]any{"declared_destinations": []any{"192.0.2.1:123"}}}}
	never := true
	deny := []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: "command", Effect: settings.ApprovalEffectDeny}}
	policies := map[string]settings.ApprovalConfig{
		"never ask": {NeverAsk: &never},
		"denied":    {Rules: deny},
	}
	for _, posture := range gate.AllPostures() {
		policies[string(posture)] = settings.ApprovalConfig{Posture: posture}
	}
	for name, policy := range policies {
		t.Run(name, func(t *testing.T) {
			admissiontest.Enable(t)
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create approval store", err)
			testutil.FailErr(t, "set policy", store.PutGlobal(policy))
			approvals := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
			registry := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register command", registry.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				return "done", nil
			}))
			executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvals), registry, "implement")
			executor.Capabilities.SetDirectIPCapabilityRuntime(approvalstate.NewDirectIPCapabilityRuntime(approvals.(hitl.CapabilityGrantStore)))
			executor.Capabilities.SetApprovalsDisabled(func(string) bool { return store.NeverAsk() })
			call := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "chat", ToolCallID: "call", Agent: "implement"},
				Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: t.TempDir(), IsPrimary: true}}, ActiveRootID: "root"},
			}
			standing := func(field string) capabilitygrants.Standing {
				t.Helper()
				all, err := executor.Process.CapabilityStandings(t.Context(), call, toolcontract.CapabilityRequestFields())
				testutil.FailErr(t, "read standings", err)
				var fields []string
				var found capabilitygrants.Standing
				for _, s := range all {
					fields = append(fields, s.Field)
					if s.Field == field {
						found = s
					}
				}
				if !slices.Equal(fields, toolcontract.CapabilityRequestFields()) {
					t.Fatalf("fields = %q", fields)
				}
				return found
			}
			for _, request := range requests {
				field := request.field
				manager := &permittingHITL{asyncHITL: &asyncHITL{requested: make(chan struct{}, 4)}, approvals: approvals}
				manager.approve()
				executor.Approvals.SetCheckpointManager(t.Context(), manager, approvals)
				before := standing(field)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				_, err := executor.Invoke(ctx, "command", map[string]any{"command": "/usr/bin/id", "capability_request": map[string]any{field: request.value}}, call)
				cancel()
				asked := len(manager.requested) > 0
				if (before.State == capabilitygrants.StateDenied) != (err != nil) {
					t.Fatalf("%s: standing %+v, invocation returned %v", field, before, err)
				}
				if err != nil {
					continue
				}
				if before.State != capabilitygrants.StateRequestable || before.AskRequired == nil || *before.AskRequired != asked {
					t.Fatalf("%s: standing %+v, invocation asked %t", field, before, asked)
				}
				if !asked {
					continue
				}
				_, err = approvals.ApplyGrant(executionLease(t, manager.request, field))
				testutil.FailErr(t, "apply chat grant", err)
				if after := standing(field); after.State != capabilitygrants.StateGranted || after.Scope != hitl.ApprovalGrantScopeChat || *after.AskRequired {
					t.Fatalf("%s: standing with a chat grant = %+v", field, after)
				}
			}
		})
	}
}

// permittingHITL answers a card as a person does who allows this one action: it
// installs the authority of that option before the approval is seen.
type permittingHITL struct {
	*asyncHITL
	approvals hitl.ApprovalGate
}

func (m *permittingHITL) RequestCheckpoint(ctx context.Context, request hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	plan, err := hitl.CompileCheckpointApprovalPlan(request)
	if err != nil {
		return nil, err
	}
	for _, option := range plan.Options {
		if option.Kind != hitl.ApprovalOptionCurrentAction {
			continue
		}
		for _, delta := range option.Authority {
			if delta.Grant == nil {
				continue
			}
			if _, err := m.approvals.ApplyGrant(*delta.Grant); err != nil {
				return nil, err
			}
		}
	}
	return m.asyncHITL.RequestCheckpoint(ctx, request)
}

// executionLease is the chat grant the card itself offered.
func executionLease(t *testing.T, request hitl.CheckpointRequest, field string) hitl.ApprovalGrant {
	t.Helper()
	plan, err := hitl.CompileCheckpointApprovalPlan(request)
	testutil.FailErr(t, "compile approval", err)
	for _, option := range plan.Options {
		for _, delta := range option.Authority {
			if delta.Grant != nil && delta.Grant.Scope == hitl.ApprovalGrantScopeChat && (delta.Grant.Predicate.Pattern == field || field == "direct_ip" && delta.Grant.Predicate.DirectIP != nil) {
				return *delta.Grant
			}
		}
	}
	t.Fatalf("the %s card offers no chat grant", field)
	return hitl.ApprovalGrant{}
}

// Without a sandbox, the two permissions that widen one are unsupported, as the
// refusal of a command that requests them says.
func TestCapabilitiesThatNeedASandboxAreUnsupportedWithoutOne(t *testing.T) {
	t.Setenv("LYCAON_SANDBOX", "off")
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register command", registry.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "done", nil }))
	executor := toolexecution.NewExecutor(nil, registry, "implement")
	call := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "chat", ToolCallID: "call"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: t.TempDir(), IsPrimary: true}}, ActiveRootID: "root"},
	}
	standings, err := executor.Process.CapabilityStandings(t.Context(), call, toolcontract.CapabilityRequestFields())
	testutil.FailErr(t, "read standings", err)
	for _, field := range []string{"process_control", "credential_store"} {
		_, err := executor.Invoke(t.Context(), "command", map[string]any{"command": "/usr/bin/id", "capability_request": map[string]any{field: true}}, call)
		if err == nil {
			t.Fatalf("%s ran without a sandbox", field)
		}
		if i := slices.IndexFunc(standings, func(s capabilitygrants.Standing) bool { return s.Field == field }); standings[i].State != capabilitygrants.StateUnsupported {
			t.Errorf("%s = %+v, invocation returned %v", field, standings[i], err)
		}
	}
}

// A field the agent's tools do not accept is unsupported unless it is held.
func TestCapabilityStandingsFollowTheOfferedFields(t *testing.T) {
	admissiontest.Enable(t)
	executor := toolexecution.NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
	call := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "chat"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: t.TempDir(), IsPrimary: true}}, ActiveRootID: "root"},
	}
	standings, err := executor.Process.CapabilityStandings(t.Context(), call, nil)
	testutil.FailErr(t, "read standings", err)
	for _, s := range standings {
		if s.State != capabilitygrants.StateUnsupported || s.Scope != "" || s.AskRequired != nil {
			t.Errorf("unoffered %s = %+v", s.Field, s)
		}
	}
}
