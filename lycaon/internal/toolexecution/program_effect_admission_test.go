package toolexecution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type programEffectPolicy struct{ effects toolcontract.CommandEffects }

func (p programEffectPolicy) Evaluate(context.Context, platform.PolicyContext) (*platform.PolicyDecision, error) {
	return &platform.PolicyDecision{Allowed: true}, nil
}
func (p programEffectPolicy) FreezeCommandProfile(ctx context.Context, _ string) (context.Context, toolcontract.CommandEffects, error) {
	return ctx, p.effects, nil
}

func (programEffectPolicy) PinnedRecordsReach(context.Context, string, string, recordrelations.Topology) (recordrelations.Reach, bool) {
	return recordrelations.Reach{}, true
}

func (programEffectPolicy) CommandOperationAllowed(context.Context, string, string, string) (bool, error) {
	return true, nil
}

func TestBoundProgramModePreservesProfileAndSourceInEffectRefusal(t *testing.T) {
	registry := tools.NewDefaultRegistry()
	for _, name := range []string{"read", "write"} {
		contract, _ := toolcontract.Lookup(name)
		testutil.FailErr(t, "register actual owner declaration", registry.RegisterDefinition(tools.Definition{Meta: tools.ToolMeta{Name: name, ArgsSchema: map[string]any{"type": "object"}}, Contract: contract, Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			t.Fatal("admission executed owner")
			return "", nil
		}}))
	}
	invocation := toolcontract.OperationInvocation{Kind: toolcontract.ProgramChildInvocation, Identity: toolcontract.ExecutionIdentity{ProgramID: "program", NodeID: "node", ExecutionID: "child"}, ActorID: "principal", SessionID: "session", Scope: toolcontract.OperationScope{Kind: toolcontract.SessionOperationScope}, SourceUnitID: "source", Span: toolcontract.SourceSpan{StartByte: 4, EndByte: 8, Line: 2, Column: 3}, CatalogDigest: toolcontract.LanguageCatalogDigest()}
	readonly, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	read, _ := registry.Definition("read")
	write, _ := registry.Definition("write")
	for _, profile := range []string{"worker_readonly", "explore_readonly", "plan_review_readonly", "observe_investigate", "observe_plan", "observe_synthesis", "spec"} {
		t.Run(profile, func(t *testing.T) {
			executor := NewExecutor(programEffectPolicy{effects: readonly}, registry, profile)
			surface, err := executor.Metadata.FreezeProgramSurface(t.Context(), platform.ToolFilter{ProfileID: profile}, []toolcontract.OperationDefinition{read.Operation, write.Operation})
			testutil.FailErr(t, "freeze read-only operation surface", err)
			readMode := read.Operation.Facts().Commands[0].Effects[0].Mode
			testutil.FailErr(t, "admit read-only catalog mode", surface.ValidateBound(read.Operation, invocation, "cat", readMode, nil))
			writeMode := write.Operation.Facts().Commands[0].Effects[0].Mode
			err = surface.ValidateBound(write.Operation, invocation, "tee", writeMode, nil)
			var rejected *toolrejection.ToolReject
			if !errors.As(err, &rejected) || rejected.Code != policycode.CommandEffectNotAllowed || rejected.OwnerRef != write.Contract.Owner || rejected.Data["profile"] != profile || rejected.Data["source_start_byte"] != 4 {
				t.Fatalf("lost operation/profile/source refusal: %+v", err)
			}
			if err := surface.ValidateBound(write.Operation, invocation, "tee", "invented-mode", nil); err == nil {
				t.Fatal("invented mode admitted")
			}
		})
	}
}

func TestProgramSurfaceFreezesProductionProfileAndWorkerOverlayTogether(t *testing.T) {
	readOnly, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	all, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	boundary := sandbox.NewBoundary(sandbox.Config{}, nil)
	lookups := 0
	boundary.SetProfileSource(func(_ context.Context, sessionID string) []sandbox.ToolProfile {
		lookups++
		if sessionID != "worker-session" {
			t.Fatalf("lost worker session %q", sessionID)
		}
		if lookups > 1 {
			return []sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{"read": true, "write": true}, CommandEffects: all}}
		}
		return []sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{"read": true}, DenyTools: []string{"write"}, CommandEffects: readOnly}}
	})
	registry := tools.NewDefaultRegistry()
	for _, name := range []string{"read", "write"} {
		contract, _ := toolcontract.Lookup(name)
		testutil.FailErr(t, "register frozen owner", registry.RegisterDefinition(tools.Definition{Meta: tools.ToolMeta{Name: name, ArgsSchema: map[string]any{"type": "object"}}, Contract: contract, Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			t.Fatal("profile capture dispatched handler")
			return "", nil
		}}))
	}
	executor := NewExecutor(NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), nil), registry, "fixture")
	ctx := sandbox.WithSessionID(t.Context(), "worker-session")
	surface, err := executor.Metadata.FreezeProgramSurface(ctx, platform.ToolFilter{ProfileID: "fixture"}, []toolcontract.OperationDefinition{nativeDefinition(t, "read"), nativeDefinition(t, "write")})
	testutil.FailErr(t, "freeze production approval/profile boundary", err)
	if lookups != 1 || !surface.allowed.Allows(readOnly) || surface.allowed.Allows(all) {
		t.Fatalf("profile capture changed between effect and exposure: lookups=%d classes=%v", lookups, surface.allowed.Classes())
	}
	write, _ := registry.Definition("write")
	if err := surface.selection.offered.Validate(write.Operation, toolcontract.OperationInvocation{}); err == nil {
		t.Fatal("later overlay leaked hidden write into frozen surface")
	}
}

func TestCoordinatorCommandSurfaceIntersectsActualPostureDeclaration(t *testing.T) {
	all, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec, toolcontract.CommandNetworkEgress)
	executor := NewExecutor(programEffectPolicy{effects: all}, tools.NewDefaultRegistry(), "coordinator")
	read, write := nativeDefinition(t, "read"), nativeDefinition(t, "write")
	invocation, _ := frameFixture(t)
	for _, surfaceID := range []string{"observe_investigate", "observe_plan", "observe_synthesis"} {
		t.Run(surfaceID, func(t *testing.T) {
			surface, err := executor.Metadata.FreezeProgramSurface(t.Context(), platform.ToolFilter{ProfileID: "coordinator", SurfaceID: surfaceID}, []toolcontract.OperationDefinition{read, write})
			testutil.FailErr(t, "capture actual read-only posture", err)
			testutil.FailErr(t, "admit native read", surface.ValidateBound(read, invocation, "cat", read.Facts().Commands[0].Effects[0].Mode, nil))
			if err := surface.ValidateBound(write, invocation, "tee", write.Facts().Commands[0].Effects[0].Mode, nil); err == nil {
				t.Fatal("coordinator profile widened read-only posture")
			}
		})
	}
	for _, surfaceID := range []string{"", "invented-surface"} {
		if _, err := executor.Metadata.FreezeProgramSurface(t.Context(), platform.ToolFilter{ProfileID: "coordinator", SurfaceID: surfaceID}, []toolcontract.OperationDefinition{read}); err == nil {
			t.Fatal("missing coordinator posture admitted")
		}
	}
}

func TestReadOnlyRemedyNeverIncludesMixedMutationArgv(t *testing.T) {
	readOnly, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	surface := ProgramSurface{allowed: readOnly, profile: "worker_readonly", selection: NativeOperationSelection{denied: map[string]map[string]bool{}}}
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load actual utility contracts", err)
	var commands []toolcontract.CommandSpecification
	for _, command := range catalog.Commands {
		if command.Name == "sed" || command.Name == "tar" {
			commands = append(commands, command)
		}
	}
	invocation, _ := frameFixture(t)
	rejection := surface.profileReject(policycode.CommandEffectNotAllowed, toolcontract.OperationFacts{Identity: "fixture", Contract: toolcontract.Contract{Owner: "filesystem"}, Commands: commands}, invocation)
	forms, _ := rejection.Data["expected_form"].(string)
	if strings.Contains(forms, "-i") || strings.Contains(forms, "-x") || strings.Contains(forms, "-c") || !strings.Contains(forms, "stream-script") || !strings.Contains(forms, "listing-or-stream-decode") {
		t.Fatalf("remedy widened allowed native forms: %q", forms)
	}
}

func TestCommandFormToolsAndProgramEntriesHonorProfileAndSurfaceAdmission(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load stock profiles", err)
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, profiles)
	registry := tools.NewDefaultRegistry()
	for _, name := range []string{"code_rewrite", "survey_repo", "summarize", "command", "verify"} {
		contract, _ := toolcontract.Lookup(name)
		testutil.FailErr(t, "register "+name, registry.RegisterDefinition(tools.Definition{
			Meta:     tools.ToolMeta{Name: name, ArgsSchema: map[string]any{"type": "object"}},
			Contract: contract,
			Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				return "ran", nil
			},
		}))
	}
	executor := NewExecutor(NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), nil), registry, "implement")
	executor.programEntries = map[string]func(map[string]any) bool{
		"command": nil,
		"verify":  func(map[string]any) bool { return false },
	}

	reach := func(profile, surface string) func(string) bool {
		programs, err := executor.Metadata.ProgramReach(t.Context(), platform.ToolFilter{ProfileID: profile, SurfaceID: surface})
		testutil.FailErr(t, "ProgramReach", err)
		return programs
	}
	for _, tc := range []struct {
		profile, surface, program string
		want                      bool
	}{
		{"implement", "", "code-rewrite", true},
		{"implement", "", "repo-map", true},
		{"implement", "", "summarize", true},
		{"explore_readonly", "", "code-rewrite", false},
		{"explore_readonly", "", "repo-map", true},
		{"explore_readonly", "", "summarize", true},
		{"editor_file", "", "code-rewrite", true},
		{"editor_file", "", "repo-map", false},
		{"editor_file", "", "summarize", true},
		{"plan_write_only", "", "code-rewrite", false},
		{"plan_write_only", "", "repo-map", false},
		{"plan_write_only", "", "summarize", true},
		{"coordinator", "implement_investigate", "code-rewrite", true},
		{"coordinator", "implement_investigate", "repo-map", true},
		{"coordinator", "implement_investigate", "summarize", true},
		{"coordinator", "implement_routing", "code-rewrite", false},
		{"coordinator", "implement_routing", "repo-map", false},
		{"coordinator", "implement_routing", "summarize", false},
		{"coordinator", "recon_reconcile", "code-rewrite", false},
		{"coordinator", "recon_reconcile", "repo-map", false},
		{"coordinator", "recon_reconcile", "summarize", true},
		{"coordinator", "implement_synthesis", "code-rewrite", false},
		{"coordinator", "implement_synthesis", "repo-map", true},
		{"coordinator", "implement_synthesis", "summarize", true},
	} {
		if got := reach(tc.profile, tc.surface)(tc.program); got != tc.want {
			t.Errorf("ProgramReach(%s, %s)(%s) = %v, want %v", tc.profile, tc.surface, tc.program, got, tc.want)
		}
	}

	for _, tc := range []struct {
		profile, tool string
		wantAllowed   bool
	}{
		{"implement", "verify", true},
		{"explore_readonly", "verify", false},
		{"editor_file", "verify", false},
		{"web_research", "command", false},
	} {
		_, err := executor.Invoke(t.Context(), tc.tool, map[string]any{"command": "true"}, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "sess", Agent: tc.profile},
		})
		if (err == nil) != tc.wantAllowed {
			t.Errorf("Invoke(%s, %s) err = %v, wantAllowed = %v", tc.profile, tc.tool, err, tc.wantAllowed)
		}
	}
}

func TestProgramModeReachSeparatesReadOnlyTarListingFromExtractionAndGitConfig(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load stock profiles", err)
	readOnly, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	profiles = append(profiles,
		sandbox.ToolProfile{
			ID:             "git_without_config",
			DenyTools:      []string{"git config"},
			CommandEffects: readOnly,
		},
		sandbox.ToolProfile{
			ID:             "session_records_only",
			CommandEffects: readOnly,
			Records:        []recordrelations.Kind{recordrelations.SessionKind},
		},
		sandbox.ToolProfile{
			ID:             "no_records",
			Records:        []recordrelations.Kind{},
			CommandEffects: readOnly,
		},
	)
	boundary := sandbox.NewBoundary(sandbox.Config{}, profiles)
	executor := NewExecutor(NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), nil), tools.NewDefaultRegistry(), "implement")

	modeReach := func(profile, surface string) func(string, string) bool {
		table, err := executor.Metadata.ProgramTable(t.Context(), platform.ToolFilter{ProfileID: profile, SurfaceID: surface})
		testutil.FailErr(t, "ProgramTable", err)
		return table.Mode
	}
	roModes := modeReach("explore_readonly", "")
	if !roModes("tar", "listing-or-stream-decode") || roModes("tar", "create-extract-compress-decompress-to-path") {
		t.Fatal("read-only profile must allow tar listing and deny tar extraction")
	}
	implModes := modeReach("implement", "")
	if !implModes("tar", "listing-or-stream-decode") || !implModes("tar", "create-extract-compress-decompress-to-path") {
		t.Fatal("implement profile must allow both tar listing and tar extraction")
	}
	gitNoCfg := modeReach("git_without_config", "")
	if !gitNoCfg("git", "selected-subcommand") || !gitNoCfg("git status", "query") || gitNoCfg("git config", "query") {
		t.Fatal("git_without_config must allow generic git/git status while denying git config")
	}

	// The real policy boundary offers the relations the profile may read and no
	// other kind; a table without record relations offers none.
	roTable, err := executor.Metadata.ProgramTable(t.Context(), platform.ToolFilter{ProfileID: "explore_readonly"})
	testutil.FailErr(t, "ProgramTable explore_readonly", err)
	roReach := toolreach.Offered([]string{"command"}).WithProgramTable(roTable)
	if !roReach.ProgramMode("sqlite3", "query") || !roReach.RecordRelation("messages", "", nil) {
		t.Fatal("real composed explore_readonly policy must offer messages record relation")
	}

	restrictedTable, err := executor.Metadata.ProgramTable(t.Context(), platform.ToolFilter{ProfileID: "session_records_only"})
	testutil.FailErr(t, "ProgramTable session_records_only", err)
	restrictedReach := toolreach.Offered([]string{"command"}).WithProgramTable(restrictedTable)
	if !restrictedReach.RecordRelation("messages", "", nil) {
		t.Fatal("session_records_only must allow session-kind relation messages")
	}
	if restrictedReach.RecordRelation("scan_findings", "r1", map[string]bool{"r1": true}) {
		t.Fatal("session_records_only must refuse root-kind relation scan_findings")
	}

	unbound := toolreach.Offered([]string{"command"}).WithProgramTable(roTable.WithRecordRelations(nil))
	if !unbound.ProgramMode("sqlite3", "query") || unbound.RecordRelation("messages", "", nil) {
		t.Fatal("a table without record relations must fail closed even when sqlite3 query is offered")
	}

	// A profile without record kinds yields a ProgramTable without records even
	// while sqlite3 is offered.
	noRecordsTable, err := executor.Metadata.ProgramTable(t.Context(), platform.ToolFilter{ProfileID: "no_records"})
	testutil.FailErr(t, "ProgramTable no_records", err)
	noRecords := toolreach.Offered([]string{"command"}).WithProgramTable(noRecordsTable)
	if !noRecords.ProgramMode("sqlite3", "query") || noRecords.RecordRelation("messages", "", nil) {
		t.Fatal("profile without record kinds must yield a table without records even when sqlite3 query is offered")
	}
}

func TestNativeAdmissionRequiresUnambiguousBeforeEffectProof(t *testing.T) {
	denied := &toolrejection.ToolReject{Code: policycode.ToolProfileDenied, BeforeEffect: true}
	unproven := &toolrejection.ToolReject{Code: denied.Code}
	for _, tc := range []struct {
		err  error
		want toolcontract.EffectCertainty
	}{
		{denied, toolcontract.EffectNone},
		{unproven, toolcontract.EffectUnknown},
		{context.Canceled, toolcontract.EffectUnknown},
		{errors.Join(denied, context.DeadlineExceeded), toolcontract.EffectUnknown},
		{errors.Join(unproven, denied), toolcontract.EffectUnknown},
		{fmt.Errorf("different stage: %w", denied), toolcontract.EffectUnknown},
	} {
		got := nativeAdmissionFailure(tc.err, toolcontract.EffectUnknown)
		if got.EffectCertainty != tc.want {
			t.Errorf("admission %v certainty=%v want=%v", tc.err, got.EffectCertainty, tc.want)
		}
	}
}

type faultProgramEffectPolicy struct {
	effects     toolcontract.CommandEffects
	freezeErr   error
	opErrTarget string
	opErr       error
}

func (faultProgramEffectPolicy) Evaluate(context.Context, platform.PolicyContext) (*platform.PolicyDecision, error) {
	return &platform.PolicyDecision{Allowed: true}, nil
}

func (p faultProgramEffectPolicy) FreezeCommandProfile(ctx context.Context, _ string) (context.Context, toolcontract.CommandEffects, error) {
	return ctx, p.effects, p.freezeErr
}

func (p faultProgramEffectPolicy) CommandOperationAllowed(_ context.Context, _, identity, _ string) (bool, error) {
	if p.opErr != nil && (p.opErrTarget == "" || p.opErrTarget == identity) {
		return false, p.opErr
	}
	return true, nil
}

func TestProgramTableRedirectPublicationAdmission(t *testing.T) {
	ctx := t.Context()
	if _, err := (*Metadata)(nil).ProgramTable(ctx, platform.ToolFilter{}); err == nil {
		t.Fatal("nil metadata must fail")
	}
	if _, err := (&Metadata{}).ProgramTable(ctx, platform.ToolFilter{}); err == nil {
		t.Fatal("missing effect boundary must fail")
	}
	boom := errors.New("boom")
	if _, err := (&Metadata{policy: faultProgramEffectPolicy{freezeErr: boom}}).ProgramTable(ctx, platform.ToolFilter{}); !errors.Is(err, boom) {
		t.Fatalf("freeze error = %v, want boom", err)
	}
	all := toolcontract.AllCommandEffects()
	if _, err := (&Metadata{policy: faultProgramEffectPolicy{effects: all}}).ProgramTable(ctx, platform.ToolFilter{SurfaceID: "no_such_surface"}); err == nil {
		t.Fatal("unknown surface must fail")
	}
	if _, err := (&Metadata{policy: faultProgramEffectPolicy{effects: all, opErr: boom}}).ProgramTable(ctx, platform.ToolFilter{}); !errors.Is(err, boom) {
		t.Fatalf("catalog op error = %v, want boom", err)
	}
	if _, err := (&Metadata{policy: faultProgramEffectPolicy{effects: all, opErrTarget: "write", opErr: boom}}).ProgramTable(ctx, platform.ToolFilter{}); !errors.Is(err, boom) {
		t.Fatalf("write op error = %v, want boom", err)
	}

	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load stock profiles", err)
	boundary := sandbox.NewBoundary(sandbox.Config{}, profiles)
	executor := NewExecutor(NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), nil), tools.NewDefaultRegistry(), "implement")

	impl, err := executor.Metadata.ProgramTable(ctx, platform.ToolFilter{ProfileID: "implement"})
	testutil.FailErr(t, "implement ProgramTable", err)
	if !impl.RedirectPublication() {
		t.Fatal("implement profile must admit RedirectPublication")
	}
	ro, err := executor.Metadata.ProgramTable(ctx, platform.ToolFilter{ProfileID: "explore_readonly"})
	testutil.FailErr(t, "explore_readonly ProgramTable", err)
	if ro.RedirectPublication() {
		t.Fatal("explore_readonly profile must deny RedirectPublication")
	}
	roSurface, err := executor.Metadata.ProgramTable(ctx, platform.ToolFilter{ProfileID: "coordinator", SurfaceID: "implement_routing"})
	testutil.FailErr(t, "coordinator implement_routing ProgramTable", err)
	if roSurface.RedirectPublication() {
		t.Fatal("implement_routing surface must deny RedirectPublication")
	}
}

func TestProgramSurfaceTableUsesFrozenContextAndCopiedFilter(t *testing.T) {
	readOnly, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	all, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	boundary := sandbox.NewBoundary(sandbox.Config{}, nil)
	lookups := 0
	boundary.SetProfileSource(func(_ context.Context, sessionID string) []sandbox.ToolProfile {
		lookups++
		if sessionID != "worker-session" {
			return []sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{"read": true, "write": true}, CommandEffects: all}}
		}
		if lookups > 1 {
			return []sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{"read": true, "write": true}, CommandEffects: all}}
		}
		return []sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{"read": true}, DenyTools: []string{"write"}, CommandEffects: readOnly}}
	})
	executor := NewExecutor(NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), nil), tools.NewDefaultRegistry(), "fixture")

	filter := platform.ToolFilter{ProfileID: "fixture"}
	freezeCtx := sandbox.WithSessionID(t.Context(), "worker-session")
	surface, err := executor.Metadata.FreezeProgramSurface(freezeCtx, filter, []toolcontract.OperationDefinition{nativeDefinition(t, "read"), nativeDefinition(t, "write")})
	testutil.FailErr(t, "freeze program surface", err)

	// Mutating the caller's filter and passing a different caller context later
	// must still build the table from the frozen context and frozen filter.
	filter.ProfileID = "other-profile"
	filter.SurfaceID = "other-surface"
	laterCtx := sandbox.WithSessionID(t.Context(), "later-session")
	table, err := surface.ProgramTable(laterCtx)
	testutil.FailErr(t, "build frozen program table", err)
	if lookups != 1 {
		t.Fatalf("ProgramTable re-queried profile source with later context: lookups=%d, want 1", lookups)
	}
	if !table.Mode("tar", "listing-or-stream-decode") {
		t.Fatal("frozen read-only table must allow tar listing")
	}
	if table.Mode("tar", "create-extract-compress-decompress-to-path") {
		t.Fatal("frozen read-only table must deny tar extraction from later context")
	}
}
