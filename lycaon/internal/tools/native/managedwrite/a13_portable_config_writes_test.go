package managedwrite_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testsecret"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
	"github.com/lycaon/lycaon/internal/tools/native/query"
	"github.com/lycaon/lycaon/internal/tools/native/textutil"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

type a13CheckpointMgr struct {
	hitl.CheckpointManager
	status api.CheckpointStatus
	reqs   []hitl.CheckpointRequest
}

func (m *a13CheckpointMgr) reset(status api.CheckpointStatus) {
	m.status = status
	m.reqs = nil
}

func (m *a13CheckpointMgr) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.reqs = append(m.reqs, req)
	return &hitl.CheckpointResponse{CheckpointID: "chk-a13", Status: api.CheckpointStatusPending}, nil
}

func (m *a13CheckpointMgr) PollCheckpoint(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	resp := &hitl.CheckpointResponse{CheckpointID: checkpointID, Status: m.status}
	if m.status != api.CheckpointStatusPending {
		resp.ResolvedBy = authzledger.ResolvedByHuman
	}
	return resp, nil
}

func (*a13CheckpointMgr) ListPendingForParent(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}

func (*a13CheckpointMgr) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

type a13Harness struct {
	t            *testing.T
	fixture      *programtest.Fixture
	sec          *testsecret.Fixture
	secDB        *db.Store
	secVault     *credentialstore.Store
	secFP        *secretmatch.Fingerprinter
	checkpoints  *a13CheckpointMgr
	matcher      *secretmatch.Matcher
	resolveCalls atomic.Int64
	resolveOK    atomic.Int64
	oldRef       string
	newRef       string
	otherSessRef string
	oldVal       string
	newVal       string
	oldFrag      string
	newFrag      string
	onResolve    func()
}

func (h *a13Harness) assertNoSecretExposure(t *testing.T, text string) {
	t.Helper()
	exposure.Absent(t, text, h.oldVal, h.newVal, h.oldFrag, h.newFrag)
}

func newA13Harness(t *testing.T, profile sandbox.ToolProfile) *a13Harness {
	t.Helper()
	h := &a13Harness{
		t:       t,
		oldFrag: "A13OLDTOK9X7Q2M",
		newFrag: "A13NEWTOK4V8W5P",
		oldVal:  `synthetic-old-A13OLDTOK9X7Q2M-^$.*+?[](){}|&/\"'`,
		newVal:  `synthetic-new-A13NEWTOK4V8W5P-/\|&"'$1🔐`,
	}
	f := programtest.New(t, programtest.Options{
		Session: "sess-a13",
		Tools:   []string{"jq", "write"},
	})
	h.fixture = f
	if profile.ID != "" {
		f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
			return []sandbox.ToolProfile{profile}
		})
	}
	f.Configure = func(tc *tools.ToolContext) {
		tc.Identity.ProjectID = "proj-a13"
		tc.Identity.SessionID = "sess-a13"
		tc.Identity.ParentSessionID = "sess-a13"
		if profile.ID != "" {
			tc.Identity.Agent = profile.ID
		}
	}

	h.secDB = testdbfixture.Open(t, "secrets.db")
	testdbseed.InsertProject(t, h.secDB, "proj-a13")
	testdbseed.InsertSession(t, h.secDB, "sess-a13", "proj-a13")
	h.secVault = credentialstoretest.Open(t, credentialstore.Slot{
		Path:      filepath.Join(t.TempDir(), credentialstore.VaultBasename),
		Namespace: credentialstore.NamespaceManagedSecrets,
		Context:   "a13 boundary fixture",
	}, func(id string) bool { _, err := uuid.Parse(id); return err == nil })
	secFP, err := secretmatch.NewFingerprinter(bytes.Repeat([]byte{0x5a}, 32))
	testutil.FailErr(t, "create secret fingerprinter", err)
	h.secFP = secFP
	secSvc := secretcap.NewWithStore(h.secDB, h.secVault, nil)
	secSvc.SetFingerprinter(secFP)
	h.sec = &testsecret.Fixture{
		Service: secSvc,
		Access: secretcap.ResolveContext{
			ProjectID: "proj-a13", ChatSessionID: "sess-a13", SessionID: "sess-a13",
		},
		PersonID:      testdbseed.OwnerID(t, h.secDB),
		Fingerprinter: secFP,
	}
	h.oldRef = h.sec.Put(t, "OLD_KEY", h.oldVal, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	h.newRef = h.sec.Put(t, "NEW_KEY", h.newVal, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	otherSec := testsecret.New(t, "proj-a13", "other-chat", "other-chat")
	h.otherSessRef = otherSec.Put(t, "OTHER_KEY", "other-session-secret-val", secretcap.ScopeChat, secretcap.OriginGenerated).Reference

	m, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "BuildMatcher", err)
	fp, err := secretmatch.NewFingerprinter(bytes.Repeat([]byte{0x3c}, 32))
	testutil.FailErr(t, "fingerprinter", err)
	m.SetFingerprinter(fp)
	m.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{
			{
				Name: "OLD_KEY", Container: "managed secret", Secret: h.oldVal,
				RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
				Source: secretmatch.SourceRememberedMatch, Retired: true, NonDisclosable: true,
			},
			{
				Name: "NEW_KEY", Container: "managed secret", Secret: h.newVal,
				RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
				Source: secretmatch.SourceRememberedMatch, Reference: h.newRef, NonDisclosable: true,
			},
		}
	})
	h.matcher = m

	profileID := "fixture"
	if profile.ID != "" {
		profileID = profile.ID
	}
	executor := toolexecution.NewExecutor(
		toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), nil),
		f.Runtime.Registry,
		profileID,
	)
	executor.Secrets.SetSecretMatcher(m)
	executor.Secrets.SetSecretResolver(h.sec.Service)
	executor.Network.SetEgressPostureSource(func(string) gate.Posture { return gate.PostureBalanced })
	h.checkpoints = &a13CheckpointMgr{status: api.CheckpointStatusApproved}
	executor.Approvals.SetCheckpointManager(t.Context(), h.checkpoints, nil)
	f.Runtime.Executor = executor

	h.wireProgramOwners(t)
	return h
}

func (h *a13Harness) wrapFileSecretResolver(admitted *tools.ToolContext) {
	if admitted.Effects.ResolveFileSecretWrite == nil {
		return
	}
	orig := admitted.Effects.ResolveFileSecretWrite
	admitted.Effects.ResolveFileSecretWrite = func(ctx context.Context, tc tools.ToolContext, rr tools.FileSecretWriteRequest) (*secretcap.Resolution, error) {
		h.resolveCalls.Add(1)
		if h.onResolve != nil {
			h.onResolve()
		}
		res, err := orig(ctx, tc, rr)
		if err == nil {
			h.resolveOK.Add(1)
		}
		return res, err
	}
}

func (h *a13Harness) wireProgramOwners(t *testing.T) {
	t.Helper()
	f := h.fixture
	writeTool := &native.WriteTool{Boundary: f.Boundary}
	queryOwners, err := query.NewOwners(native.ExecutionRevisions{Boundary: f.Boundary}, f.Recorder, writeTool)
	testutil.FailErr(t, "query owners", err)
	textOwners, err := textutil.NewOwners(native.ExecutionRevisions{Boundary: f.Boundary}, f.Recorder)
	testutil.FailErr(t, "text owners", err)
	textOwners.Write = writeTool
	mutOwners, err := mutation.NewOwners(native.ExecutionRevisions{Boundary: f.Boundary}, f.Recorder, mutation.Operations{
		Write: writeTool, Delete: &native.DeleteTool{Boundary: f.Boundary}, Move: &native.MoveTool{Boundary: f.Boundary},
		Copy: &native.CopyTool{Boundary: f.Boundary}, Mkdir: &native.MkdirTool{Boundary: f.Boundary},
		Chmod: &native.ChmodTool{Boundary: f.Boundary}, Chown: &native.ChownTool{Boundary: f.Boundary},
		Times: &native.TimesTool{Boundary: f.Boundary}, Extract: &native.ExtractArchiveTool{Boundary: f.Boundary},
	})
	testutil.FailErr(t, "mutation owners", err)

	f.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		qScoped := *queryOwners
		qScoped.Revisions.Memory = memory
		tScoped := *textOwners
		tScoped.Revisions.Memory = memory
		mScoped := *mutOwners
		mScoped.Revisions.Memory, mScoped.Admission = memory, admission
		pub := &mutation.Publication{Owners: &mScoped, Program: mutation.Program{Paths: paths}, Tools: tc}
		return command.ProgramOwners{
			BindFileIO: func(frame *projectpaths.ProgramPaths, admit tools.CommandOutputAdmission) commandprogram.FileIO {
				bound := *pub
				bound.Program, bound.Admission = mutation.Program{Paths: frame}, admit
				return commandprogram.FileIO{Input: &bound, Publication: &bound}
			},
			Natives: map[string]command.NativeOperation{
				"sed": {
					Tool: "sed",
					SelectMode: func(ctx context.Context, argv commandprogram.Fields) (string, bool) {
						return tScoped.SelectMode(ctx, memory, argv)
					},
					Prepare: func(ctx context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
						req.Invocation.Scope.Directory = frame.Cwd().DisplayPath
						ports := textutil.Ports{ToolContext: frame.ToolContext(), Memory: memory, Admission: admission, Publication: pub}
						prepared, err := tScoped.PrepareNative(ctx, frame, ports, req)
						if err != nil {
							return command.NativePrepared{}, err
						}
						return command.NativePrepared{
							Mode: prepared.Mode, Review: prepared.Review, Release: prepared.Close,
							ManagedWrite: prepared.ManagedWrite.ToToolRequest(), PlacesSecrets: prepared.PlacesSecrets, SecretWriteTools: prepared.SecretWriteTools(),
							Invoke: func(ctx context.Context, admitted tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
								h.wrapFileSecretResolver(&admitted)
								ports.ToolContext = admitted
								return prepared.InvokeOwner(ctx, ports, streams)
							},
						}, nil
					},
				},
				"yq": {
					Tool: "jq",
					SelectMode: func(_ context.Context, argv commandprogram.Fields) (string, bool) {
						return qScoped.SelectMode(argv)
					},
					Prepare: func(ctx context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
						prepared, err := qScoped.Prepare(ctx, query.Program{Paths: frame}, req)
						if err != nil {
							return command.NativePrepared{}, err
						}
						denied, _ := prepared.ManagedWrite.LegacyDeniedTools()
						return command.NativePrepared{
							Mode: prepared.Mode, Review: prepared.Review,
							ManagedWrite: prepared.ManagedWrite.ToToolRequest(), SecretWriteTools: denied,
							Invoke: func(ctx context.Context, admitted tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
								h.wrapFileSecretResolver(&admitted)
								return prepared.InvokeOwner(ctx, admitted, streams)
							},
						}, nil
					},
				},
			},
		}, nil
	}
}

func (h *a13Harness) run(ctx context.Context, script string) (command.ProgramOutcome, string, error) {
	ctx = toolexecution.WithSecretBindings(ctx, map[string]string{
		"OLD":   h.oldRef,
		"NEW":   h.newRef,
		"OTHER": h.otherSessRef,
	})
	raw, err := h.fixture.Call(h.t, ctx, script)
	var out command.ProgramOutcome
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	return out, raw, err
}

// TestA13PortableConfigWritesEndToEnd exercises sed and yq guarded rotations,
// instrumented zero-resolution invariants on denied syntax/targets/cross-session
// refs, masked rereads, custody, and legacy profile denial enforcement.
func TestA13PortableConfigWritesEndToEnd(t *testing.T) {
	allEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "effects", err)
	h := newA13Harness(t, sandbox.ToolProfile{ID: "implement", CommandEffects: allEffects})

	// Seed files.
	envFile := filepath.Join(h.fixture.Dir, "app.env")
	yamlFile := filepath.Join(h.fixture.Dir, "config.yaml")
	duplicateKeys := filepath.Join(h.fixture.Dir, "twice.yaml")
	testutil.FailErr(t, "seed app.env", os.WriteFile(envFile, []byte("API_KEY="+h.oldVal+"\nOTHER=1\n"), 0o600))
	escapedOld := strings.ReplaceAll(strings.ReplaceAll(h.oldVal, `\`, `\\`), `"`, `\"`)
	testutil.FailErr(t, "seed config.yaml", os.WriteFile(yamlFile, []byte("# db\ndatabase:\n  password: \""+escapedOld+"\"\n"), 0o600))
	testutil.FailErr(t, "seed twice.yaml", os.WriteFile(duplicateKeys, []byte("db:\n  password: old\n  password: older\n"), 0o600))

	// 1. Denied syntax and denied targets produce ZERO resolutions and ZERO writes.
	deniedCommands := []string{
		`sed "s/^API_KEY=$OLD$/API_KEY=$NEW/" app.env`,
		`sed -i.bak "s/^API_KEY=$OLD$/API_KEY=$NEW/" app.env`,
		`sed -n -i "s/^API_KEY=$OLD$/API_KEY=$NEW/p" app.env`,
		`sed -i "s/^API_KEY=$OLD$/API_KEY=$NEW/" /etc/hosts`,
		`yq --arg v "$NEW" '.database.password = $v' config.yaml`,
		`yq -i --arg v "$NEW" '.database.password = ($v | length)' config.yaml`,
		`yq -i --arg v "$NEW" '.db.password = $v' twice.yaml`,
		`yq -i --arg v "$NEW" '.database.password = $v' /etc/hosts`,
	}
	for _, cmd := range deniedCommands {
		callsBefore := h.resolveCalls.Load()
		out, raw, runErr := h.run(t.Context(), cmd)
		if runErr == nil && out.Status == 0 {
			t.Fatalf("denied command %q unexpectedly succeeded: %s", cmd, raw)
		}
		if h.resolveCalls.Load() != callsBefore {
			t.Fatalf("denied command %q triggered %d resolution(s), want 0", cmd, h.resolveCalls.Load()-callsBefore)
		}
		h.assertNoSecretExposure(t, raw)
	}

	// 2. Cross-session reference produces ZERO successful resolutions and ZERO writes.
	okBefore := h.resolveOK.Load()
	out, raw, _ := h.run(t.Context(), `yq -i --arg v "$OTHER" '.database.password = $v' config.yaml`)
	if out.Status == 0 {
		t.Fatalf("cross-session yq unexpectedly succeeded: %s", raw)
	}
	if h.resolveOK.Load() != okBefore {
		t.Fatalf("cross-session ref produced %d successful resolutions, want 0", h.resolveOK.Load()-okBefore)
	}

	// 3. Successful guarded rotation via sed spelling.
	out, raw, err = h.run(t.Context(), `sed -i "s|^API_KEY=$OLD$|API_KEY=$NEW|" app.env`)
	testutil.FailErr(t, "sed guarded rotation", err)
	if out.Status != 0 {
		t.Fatalf("sed guarded rotation failed: status=%d raw=%s", out.Status, raw)
	}
	h.assertNoSecretExposure(t, raw)
	envAfter, err := os.ReadFile(envFile)
	testutil.FailErr(t, "read app.env", err)
	if string(envAfter) != "API_KEY="+h.newVal+"\nOTHER=1\n" {
		t.Fatalf("app.env after sed = %q", string(envAfter))
	}
	// Verify masked reread masks new secret to reference token.
	projected, _ := h.matcher.ProjectLabeledWhere(t.Context(), "", string(envAfter), func(secretmatch.Match) bool { return true })
	if projected != "API_KEY="+h.newRef+"\nOTHER=1\n" {
		t.Fatalf("masked reread of app.env = %q, want %q", projected, "API_KEY="+h.newRef+"\nOTHER=1\n")
	}

	// 4. Successful guarded rotation via yq spelling.
	out, raw, err = h.run(t.Context(), `yq -i --arg old "$OLD" --arg v "$NEW" 'select(.database.password == $old) | .database.password = $v' config.yaml`)
	testutil.FailErr(t, "yq guarded rotation", err)
	if out.Status != 0 {
		t.Fatalf("yq guarded rotation failed: status=%d raw=%s", out.Status, raw)
	}
	h.assertNoSecretExposure(t, raw)
	yamlAfter, err := os.ReadFile(yamlFile)
	testutil.FailErr(t, "read config.yaml", err)
	if !strings.Contains(string(yamlAfter), "# db") || !strings.Contains(string(yamlAfter), h.newFrag) {
		t.Fatalf("config.yaml after yq = %q", string(yamlAfter))
	}
	var parsedAfter struct {
		Database struct {
			Password string `yaml:"password"`
		} `yaml:"database"`
	}
	testutil.FailErr(t, "decode config.yaml", yaml.Unmarshal(yamlAfter, &parsedAfter))
	if parsedAfter.Database.Password != h.newVal {
		t.Fatalf("decoded config.yaml password = %q, want %q", parsedAfter.Database.Password, h.newVal)
	}

	// 5. Verify use history recorded DeliveryHandedOff for both rotations.
	history, err := h.sec.Service.Uses(t.Context(), "proj-a13", h.newRef, 0)
	testutil.FailErr(t, "read uses", err)
	if len(history.Items) < 2 {
		t.Fatalf("expected at least 2 uses for newRef, got %d", len(history.Items))
	}
	for i, item := range history.Items {
		if item.Delivery != secretcap.DeliveryHandedOff {
			t.Fatalf("use[%d].Delivery = %v, want DeliveryHandedOff", i, item.Delivery)
		}
	}
}

// TestA13ScalarTargetValidationPrecedesSecretResolution verifies that
// value-independent scalar target errors (incompatible parent, invalid array
// index, absent guarded target) produce ZERO secret lookups,
// unchanged disk bytes, and zero new custody entries through native dispatch,
// while allowed new leaf creation and guarded rotation still succeed.
func TestA13ScalarTargetValidationPrecedesSecretResolution(t *testing.T) {
	allEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "effects", err)
	h := newA13Harness(t, sandbox.ToolProfile{ID: "implement", CommandEffects: allEffects})

	escapedOld := strings.ReplaceAll(strings.ReplaceAll(h.oldVal, `\`, `\\`), `"`, `\"`)
	yamlFile := filepath.Join(h.fixture.Dir, "target.yaml")
	initial := "scalar_parent: hello\nitems:\n  - one\nnested:\n  child: val\n  password: \"" + escapedOld + "\"\n"
	testutil.FailErr(t, "seed target.yaml", os.WriteFile(yamlFile, []byte(initial), 0o600))

	impossibleCases := []struct {
		name string
		cmd  string
	}{
		{"incompatible_parent_key_on_scalar", `yq -i --arg v "$NEW" '.scalar_parent.sub = $v' target.yaml`},
		{"incompatible_parent_index_on_map", `yq -i --arg v "$NEW" '.nested[0] = $v' target.yaml`},
		{"absent_guarded_target", `yq -i --arg old "$OLD" --arg v "$NEW" 'select(.nested.missing == $old) | .nested.missing = $v' target.yaml`},
		{"absent_guarded_parent", `yq -i --arg old "$OLD" --arg v "$NEW" 'select(.nope.password == $old) | .nope.password = $v' target.yaml`},
	}

	usesBefore, err := h.sec.Service.Uses(t.Context(), "proj-a13", h.newRef, 0)
	testutil.FailErr(t, "uses before", err)

	for _, tc := range impossibleCases {
		t.Run(tc.name, func(t *testing.T) {
			callsBefore := h.resolveCalls.Load()
			out, raw, runErr := h.run(t.Context(), tc.cmd)
			if runErr == nil && out.Status == 0 {
				t.Fatalf("%s unexpectedly succeeded: %s", tc.name, raw)
			}
			if h.resolveCalls.Load() != callsBefore {
				t.Fatalf("%s triggered %d secret lookup(s), want 0", tc.name, h.resolveCalls.Load()-callsBefore)
			}
			disk, err := os.ReadFile(yamlFile)
			testutil.FailErr(t, "read target.yaml", err)
			if string(disk) != initial {
				t.Fatalf("%s mutated target.yaml: got %q", tc.name, string(disk))
			}
			h.assertNoSecretExposure(t, raw)
		})
	}

	usesAfterDenied, err := h.sec.Service.Uses(t.Context(), "proj-a13", h.newRef, 0)
	testutil.FailErr(t, "uses after denied", err)
	if len(usesAfterDenied.Items) != len(usesBefore.Items) {
		t.Fatalf("denied scalar targets created %d new custody records, want 0", len(usesAfterDenied.Items)-len(usesBefore.Items))
	}

	// Positive control 1: allowed new leaf creation inside an existing mapping.
	out, raw, err := h.run(t.Context(), `yq -i --arg v "$NEW" '.nested.added_token = $v' target.yaml`)
	testutil.FailErr(t, "new leaf creation", err)
	if out.Status != 0 {
		t.Fatalf("new leaf creation failed: status=%d raw=%s", out.Status, raw)
	}
	disk, err := os.ReadFile(yamlFile)
	testutil.FailErr(t, "read target.yaml after add", err)
	if !strings.Contains(string(disk), "added_token:") {
		t.Fatalf("target.yaml missing added_token: %q", string(disk))
	}

	// Positive control 2: guarded rotation succeeds.
	out, raw, err = h.run(t.Context(), `yq -i --arg old "$OLD" --arg v "$NEW" 'select(.nested.password == $old) | .nested.password = $v' target.yaml`)
	testutil.FailErr(t, "guarded rotation control", err)
	if out.Status != 0 {
		t.Fatalf("guarded rotation control failed: status=%d raw=%s", out.Status, raw)
	}
	h.assertNoSecretExposure(t, raw)

	// Duplicate JSON object members (direct, nested, escape-equivalent) refuse
	// with ZERO secret lookups and leave all bytes unchanged.
	dupFixtures := map[string]string{
		"dup_direct.json": "{\"a\":1,\"a\":2,\"other\":\"keep\"}\n",
		"dup_nested.json": "{\"nested\":{\"k\":1,\"k\":2},\"other\":\"keep\"}\n",
		"dup_escape.json": "{\"a\":1,\"\\u0061\":2,\"other\":\"keep\"}\n",
	}
	for name, body := range dupFixtures {
		p := filepath.Join(h.fixture.Dir, name)
		testutil.FailErr(t, "seed "+name, os.WriteFile(p, []byte(body), 0o600))
		callsBefore := h.resolveCalls.Load()
		out, raw, runErr := h.run(t.Context(), `yq -i --arg v "$NEW" '.other = $v' `+name)
		if runErr == nil && out.Status == 0 {
			t.Fatalf("%s unexpectedly succeeded: %s", name, raw)
		}
		if h.resolveCalls.Load() != callsBefore {
			t.Fatalf("%s triggered %d secret lookup(s), want 0", name, h.resolveCalls.Load()-callsBefore)
		}
		disk, err := os.ReadFile(p)
		testutil.FailErr(t, "read "+name, err)
		if string(disk) != body {
			t.Fatalf("%s mutated despite duplicate-key refusal: %q", name, string(disk))
		}
		h.assertNoSecretExposure(t, raw)
	}
}

// TestA13PortableEditEquivalentsAndRevisionConflict exercises line ranges,
// EOF/no-final-newline preservation, indentation preservation, paths with
// spaces, and same-destination revision conflict detection.
func TestA13PortableEditEquivalentsAndRevisionConflict(t *testing.T) {
	allEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "effects", err)
	h := newA13Harness(t, sandbox.ToolProfile{ID: "implement", CommandEffects: allEffects})

	// 1. Line range + indentation + no-final-newline + path with spaces via sed.
	spacedPath := filepath.Join(h.fixture.Dir, "my configs", "service.env")
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(spacedPath), 0o755))
	initial := "  # header\n  TOKEN=" + h.oldVal + "\n  TOKEN=keep-line-3\n  TAIL=no-nl"
	testutil.FailErr(t, "seed service.env", os.WriteFile(spacedPath, []byte(initial), 0o600))

	out, raw, err := h.run(t.Context(), `sed -i "2,2s|^  TOKEN=$OLD$|  TOKEN=$NEW|" "my configs/service.env"`)
	testutil.FailErr(t, "sed line range", err)
	if out.Status != 0 {
		t.Fatalf("sed line range failed: status=%d raw=%s", out.Status, raw)
	}
	got, err := os.ReadFile(spacedPath)
	testutil.FailErr(t, "read service.env", err)
	want := "  # header\n  TOKEN=" + h.newVal + "\n  TOKEN=keep-line-3\n  TAIL=no-nl"
	if string(got) != want {
		t.Fatalf("service.env = %q, want %q", string(got), want)
	}
	h.assertNoSecretExposure(t, raw)

	// 2. Same-destination revision race: disk changes before commit -> conflict, no overwrite, delivery withheld.
	racePath := filepath.Join(h.fixture.Dir, "race.yaml")
	testutil.FailErr(t, "seed race.yaml", os.WriteFile(racePath, []byte("password: old\n"), 0o600))
	usesBefore, err := h.sec.Service.Uses(t.Context(), "proj-a13", h.newRef, 0)
	testutil.FailErr(t, "uses before race", err)

	// Simulate concurrent external writer mutating race.yaml after pin capture
	// and before WriteTool commits.
	var raceWriteErr error
	raceFired := false
	h.onResolve = func() {
		raceFired = true
		raceWriteErr = os.WriteFile(racePath, []byte("password: concurrent-external-write\n"), 0o600)
	}
	defer func() { h.onResolve = nil }()
	out, raw, runErr := h.run(t.Context(), `yq -i --arg v "$NEW" '.password = $v' race.yaml`)
	if !raceFired {
		t.Fatalf("expected concurrent race hook to fire during resolution")
	}
	testutil.FailErr(t, "concurrent race write", raceWriteErr)
	if runErr == nil && out.Status == 0 {
		t.Fatalf("expected revision conflict, got success: %s", raw)
	}
	rej := toolrejection.AsToolReject(runErr)
	if (rej == nil || rej.Code != policycode.CommandRevisionConflict) && !strings.Contains(raw, "COMMAND_REVISION_CONFLICT") {
		t.Fatalf("expected COMMAND_REVISION_CONFLICT, got err=%v raw=%s", runErr, raw)
	}
	disk, err := os.ReadFile(racePath)
	testutil.FailErr(t, "read race.yaml", err)
	if string(disk) != "password: concurrent-external-write\n" {
		t.Fatalf("concurrent write was overwritten: %q", string(disk))
	}
	usesAfter, err := h.sec.Service.Uses(t.Context(), "proj-a13", h.newRef, 0)
	testutil.FailErr(t, "uses after race", err)
	if len(usesAfter.Items) > len(usesBefore.Items) {
		latest := usesAfter.Items[0]
		if latest.Delivery == secretcap.DeliveryHandedOff {
			t.Fatalf("failed race commit recorded DeliveryHandedOff: %+v", latest)
		}
	}
	h.assertNoSecretExposure(t, raw)
}

type a13PolicyWithoutExplicitDeny struct {
	inner *toolprofiles.ProfilePolicyEngine
}

func (p *a13PolicyWithoutExplicitDeny) Evaluate(ctx context.Context, eval platform.PolicyContext) (*platform.PolicyDecision, error) {
	return p.inner.Evaluate(ctx, eval)
}

func (p *a13PolicyWithoutExplicitDeny) FreezeCommandProfile(ctx context.Context, profileID string) (context.Context, toolcontract.CommandEffects, error) {
	return p.inner.FreezeCommandProfile(ctx, profileID)
}

func (p *a13PolicyWithoutExplicitDeny) CommandOperationAllowed(ctx context.Context, profileID, identity, command string) (bool, error) {
	return p.inner.CommandOperationAllowed(ctx, profileID, identity, command)
}

// TestA13ExplicitLegacyRestrictionsBlockPortableSecretSinks verifies that
// explicit profile denies (write, edit, jq_edit) and read-only profiles block
// portable secret writes with zero secret resolutions.
func TestA13ExplicitLegacyRestrictionsBlockPortableSecretSinks(t *testing.T) {
	allEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "all effects", err)
	readOnlyEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "readonly effects", err)

	cases := []struct {
		name    string
		profile sandbox.ToolProfile
		cmd     string
	}{
		{
			name:    "readonly_profile_blocks_sed",
			profile: sandbox.ToolProfile{ID: "readonly", CommandEffects: readOnlyEffects},
			cmd:     `sed -i "s|^API_KEY=$OLD$|API_KEY=$NEW|" app.env`,
		},
		{
			name:    "readonly_profile_blocks_yq",
			profile: sandbox.ToolProfile{ID: "readonly", CommandEffects: readOnlyEffects},
			cmd:     `yq -i --arg v "$NEW" '.database.password = $v' config.yaml`,
		},
		{
			name:    "deny_write_blocks_sed",
			profile: sandbox.ToolProfile{ID: "deny-write", CommandEffects: allEffects, DenyTools: []string{"write"}},
			cmd:     `sed -i "s|^API_KEY=$OLD$|API_KEY=$NEW|" app.env`,
		},
		{
			name:    "deny_write_blocks_yq",
			profile: sandbox.ToolProfile{ID: "deny-write", CommandEffects: allEffects, DenyTools: []string{"write"}},
			cmd:     `yq -i --arg v "$NEW" '.database.password = $v' config.yaml`,
		},
		{
			name:    "deny_edit_blocks_sed",
			profile: sandbox.ToolProfile{ID: "deny-edit", CommandEffects: allEffects, DenyTools: []string{"edit"}},
			cmd:     `sed -i "s|^API_KEY=$OLD$|API_KEY=$NEW|" app.env`,
		},
		{
			name:    "deny_replace_lines_blocks_sed",
			profile: sandbox.ToolProfile{ID: "deny-replace-lines", CommandEffects: allEffects, DenyTools: []string{"replace_lines"}},
			cmd:     `sed -i "s|^API_KEY=$OLD$|API_KEY=$NEW|" app.env`,
		},
		{
			name:    "deny_replace_lines_blocks_sed_placing",
			profile: sandbox.ToolProfile{ID: "deny-replace-lines", CommandEffects: allEffects, DenyTools: []string{"replace_lines"}},
			cmd:     `sed -i "s|^API_KEY=.*|API_KEY=$NEW|" app.env`,
		},
		{
			name:    "deny_jq_edit_blocks_yq",
			profile: sandbox.ToolProfile{ID: "deny-jq-edit", CommandEffects: allEffects, DenyTools: []string{"jq_edit"}},
			cmd:     `yq -i --arg v "$NEW" '.database.password = $v' config.yaml`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newA13Harness(t, tc.profile)
			envBefore := "API_KEY=" + h.oldVal + "\n"
			yamlBefore := "database:\n  password: old\n"
			envPath := filepath.Join(h.fixture.Dir, "app.env")
			yamlPath := filepath.Join(h.fixture.Dir, "config.yaml")
			testutil.FailErr(t, "seed app.env", os.WriteFile(envPath, []byte(envBefore), 0o600))
			testutil.FailErr(t, "seed config.yaml", os.WriteFile(yamlPath, []byte(yamlBefore), 0o600))
			out, raw, runErr := h.run(t.Context(), tc.cmd)
			if runErr == nil && out.Status == 0 {
				t.Fatalf("expected denial for %s, got success: %s", tc.name, raw)
			}
			if rej := toolrejection.AsToolReject(runErr); len(tc.profile.DenyTools) > 0 && (rej == nil || rej.Code != policycode.CommandOperationNotAllowed) && !strings.Contains(raw, "COMMAND_OPERATION_NOT_ALLOWED") {
				t.Fatalf("%s: err=%v raw=%s, want the denial of %q", tc.name, runErr, raw, tc.profile.DenyTools)
			}
			if h.resolveCalls.Load() != 0 {
				t.Fatalf("%s triggered %d secret resolution(s), want 0", tc.name, h.resolveCalls.Load())
			}
			gotEnv, err := os.ReadFile(envPath)
			testutil.FailErr(t, "read app.env", err)
			if string(gotEnv) != envBefore {
				t.Fatalf("%s mutated app.env despite denial", tc.name)
			}
			gotYAML, err := os.ReadFile(yamlPath)
			testutil.FailErr(t, "read config.yaml", err)
			if string(gotYAML) != yamlBefore {
				t.Fatalf("%s mutated config.yaml despite denial", tc.name)
			}
		})
	}

}

// TestA13ProfileDeniesReachOnlyTheirOwnWrites covers mixed grants and the two
// policy compositions that decide a deny.
func TestA13ProfileDeniesReachOnlyTheirOwnWrites(t *testing.T) {
	allEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "all effects", err)

	// Mixed grants: denying replace_lines blocks sed while allowing yq and reads;
	// denying jq_edit blocks yq while allowing sed and reads.
	t.Run("mixed_grants_deny_replace_lines_allows_yq_and_read", func(t *testing.T) {
		h := newA13Harness(t, sandbox.ToolProfile{ID: "deny-replace-lines", CommandEffects: allEffects, DenyTools: []string{"replace_lines"}})
		testutil.FailErr(t, "seed config.yaml", os.WriteFile(filepath.Join(h.fixture.Dir, "config.yaml"), []byte("database:\n  password: old\n"), 0o600))
		out, raw, runErr := h.run(t.Context(), `yq -i --arg v "$NEW" '.database.password = $v' config.yaml`)
		if runErr != nil || out.Status != 0 {
			t.Fatalf("yq should succeed when only replace_lines is denied: err=%v raw=%s", runErr, raw)
		}
		readOut, readRaw, readErr := h.run(t.Context(), `yq '.database.password' config.yaml`)
		if readErr != nil || readOut.Status != 0 {
			t.Fatalf("unrelated read should succeed when only replace_lines is denied: err=%v raw=%s", readErr, readRaw)
		}
	})
	t.Run("mixed_grants_deny_jq_edit_allows_sed_and_read", func(t *testing.T) {
		h := newA13Harness(t, sandbox.ToolProfile{ID: "deny-jq-edit", CommandEffects: allEffects, DenyTools: []string{"jq_edit"}})
		testutil.FailErr(t, "seed app.env", os.WriteFile(filepath.Join(h.fixture.Dir, "app.env"), []byte("API_KEY="+h.oldVal+"\n"), 0o600))
		out, raw, runErr := h.run(t.Context(), `sed -i "s|^API_KEY=$OLD$|API_KEY=$NEW|" app.env`)
		if runErr != nil || out.Status != 0 {
			t.Fatalf("sed should succeed when only jq_edit is denied: err=%v raw=%s", runErr, raw)
		}
		readOut, readRaw, readErr := h.run(t.Context(), `sed -n '1p' app.env`)
		if readErr != nil || readOut.Status != 0 {
			t.Fatalf("unrelated read should succeed when only jq_edit is denied: err=%v raw=%s", readErr, readRaw)
		}
	})

	// Verify direct ProfilePolicyEngine composition (without ApprovalPolicyEngine)
	// also enforces explicit legacy denials with zero secret resolutions.
	t.Run("direct_profile_policy_enforces_legacy_deny", func(t *testing.T) {
		prof := sandbox.ToolProfile{ID: "direct-deny", CommandEffects: allEffects, DenyTools: []string{"edit", "jq_edit"}}
		h := newA13Harness(t, prof)
		directExec := toolexecution.NewExecutor(
			toolprofiles.NewProfilePolicyEngine(h.fixture.Boundary),
			h.fixture.Runtime.Registry,
			prof.ID,
		)
		directExec.Secrets.SetSecretMatcher(h.matcher)
		directExec.Secrets.SetSecretResolver(h.sec.Service)
		directExec.Network.SetEgressPostureSource(func(string) gate.Posture { return gate.PostureBalanced })
		directExec.Approvals.SetCheckpointManager(t.Context(), h.checkpoints, nil)
		h.fixture.Runtime.Executor = directExec

		testutil.FailErr(t, "seed app.env", os.WriteFile(filepath.Join(h.fixture.Dir, "app.env"), []byte("API_KEY="+h.oldVal+"\n"), 0o600))
		testutil.FailErr(t, "seed config.yaml", os.WriteFile(filepath.Join(h.fixture.Dir, "config.yaml"), []byte("database:\n  password: old\n"), 0o600))
		for _, cmd := range []string{
			`sed -i "s|^API_KEY=$OLD$|API_KEY=$NEW|" app.env`,
			`yq -i --arg v "$NEW" '.database.password = $v' config.yaml`,
		} {
			out, raw, runErr := h.run(t.Context(), cmd)
			if runErr == nil && out.Status == 0 {
				t.Fatalf("expected direct profile policy denial for %q, got success: %s", cmd, raw)
			}
		}
		if h.resolveCalls.Load() != 0 {
			t.Fatalf("direct profile policy denial triggered %d secret resolution(s), want 0", h.resolveCalls.Load())
		}
	})

	// Verify fail-closed behavior when policy cannot evaluate ExplicitToolDenied.
	t.Run("fail_closed_when_explicit_denial_unavailable", func(t *testing.T) {
		prof := sandbox.ToolProfile{ID: "allow-all", CommandEffects: allEffects}
		h := newA13Harness(t, prof)
		noDenyExec := toolexecution.NewExecutor(
			&a13PolicyWithoutExplicitDeny{inner: toolprofiles.NewProfilePolicyEngine(h.fixture.Boundary)},
			h.fixture.Runtime.Registry,
			prof.ID,
		)
		noDenyExec.Secrets.SetSecretMatcher(h.matcher)
		noDenyExec.Secrets.SetSecretResolver(h.sec.Service)
		noDenyExec.Network.SetEgressPostureSource(func(string) gate.Posture { return gate.PostureBalanced })
		noDenyExec.Approvals.SetCheckpointManager(t.Context(), h.checkpoints, nil)
		h.fixture.Runtime.Executor = noDenyExec

		testutil.FailErr(t, "seed app.env", os.WriteFile(filepath.Join(h.fixture.Dir, "app.env"), []byte("API_KEY="+h.oldVal+"\n"), 0o600))
		testutil.FailErr(t, "seed config.yaml", os.WriteFile(filepath.Join(h.fixture.Dir, "config.yaml"), []byte("database:\n  password: old\n"), 0o600))
		for _, cmd := range []string{
			`sed -i "s|^API_KEY=$OLD$|API_KEY=$NEW|" app.env`,
			`yq -i --arg v "$NEW" '.database.password = $v' config.yaml`,
		} {
			out, raw, runErr := h.run(t.Context(), cmd)
			if runErr == nil && out.Status == 0 {
				t.Fatalf("expected fail-closed denial for %q, got success: %s", cmd, raw)
			}
			rej := toolrejection.AsToolReject(runErr)
			if (rej == nil || rej.Code != policycode.CommandOperationNotAllowed) && !strings.Contains(raw, "COMMAND_OPERATION_NOT_ALLOWED") {
				t.Fatalf("expected COMMAND_OPERATION_NOT_ALLOWED for %q, got err=%v raw=%s", cmd, runErr, raw)
			}
		}
		if h.resolveCalls.Load() != 0 {
			t.Fatalf("fail-closed denial triggered %d secret resolution(s), want 0", h.resolveCalls.Load())
		}
	})
}

var _ = api.CheckpointKindToolApproval

type a13RetentionResources struct{}

func (a13RetentionResources) NewKeptHold() tooloutput.KeptHold {
	free := func(context.Context, tooloutput.KeptPart, int64) (func(), error) { return func() {}, nil }
	return testutil.NewKeptHold(free, free)
}

func (a13RetentionResources) Reserve(context.Context, int64) (func(), error) {
	return func() {}, nil
}

func (a13RetentionResources) ReserveProgramState(context.Context, int64) (func(), error) {
	return func() {}, nil
}

// TestA13ApprovalPreviewDeclineAndReinitReceipts verifies that:
//  1. Approval requests and previews for managed sed and yq retain managed
//     references and contain zero resolved secret values or unescaped sentinel
//     fragments.
//  2. A declined checkpoint stops at outbound screening with DeliveryWithheld
//     recorded for every involved reference, zero handoffs to the sink, zero
//     mutation, and zero leaked bytes.
//  3. Durable secret-use receipts and screening custody survive service and
//     executor reinitialization against the same SQLite DB and vault, with
//     actual post-reinit reads masking the written values.
func TestA13ApprovalPreviewDeclineAndReinitReceipts(t *testing.T) {
	h := newA13Harness(t, sandbox.ToolProfile{})
	envPath := filepath.Join(h.fixture.Dir, "app.env")
	yamlPath := filepath.Join(h.fixture.Dir, "config.yaml")
	declinedEnvPath := filepath.Join(h.fixture.Dir, "declined.env")
	declinedYAMLPath := filepath.Join(h.fixture.Dir, "declined.yaml")

	envSeed := "API_KEY=" + h.oldVal + "\n"
	yamlSeed := "database:\n  password: " + `"` + strings.ReplaceAll(strings.ReplaceAll(h.oldVal, `\`, `\\`), `"`, `\"`) + `"` + "\n"
	testutil.FailErr(t, "seed app.env", os.WriteFile(envPath, []byte(envSeed), 0o600))
	testutil.FailErr(t, "seed config.yaml", os.WriteFile(yamlPath, []byte(yamlSeed), 0o600))
	testutil.FailErr(t, "seed declined.env", os.WriteFile(declinedEnvPath, []byte(envSeed), 0o600))
	testutil.FailErr(t, "seed declined.yaml", os.WriteFile(declinedYAMLPath, []byte(yamlSeed), 0o600))

	// Positive control: unescaped sentinel fragments survive JSON/YAML encoding.
	marshaledControl, err := json.Marshal(map[string]string{"old": h.oldVal, "new": h.newVal})
	testutil.FailErr(t, "marshal control", err)
	if !strings.Contains(string(marshaledControl), h.oldFrag) || !strings.Contains(string(marshaledControl), h.newFrag) {
		t.Fatalf("sentinel fragments did not survive JSON escaping: %s", string(marshaledControl))
	}

	assertA13ApprovedPreviews(t, h, envPath, yamlPath)
	assertA13DeclinedCheckpoints(t, h, declinedEnvPath, declinedYAMLPath, envSeed, yamlSeed)
	assertA13PostReinitReadsAndReceipts(t, h)
}

func assertA13ApprovedPreviews(t *testing.T, h *a13Harness, envPath, yamlPath string) {
	t.Helper()
	// 1. Approved managed sed: inspect approval request & preview.
	h.checkpoints.reset(api.CheckpointStatusApproved)
	out, raw, err := h.run(t.Context(), `sed -i "s|^API_KEY=$OLD$|API_KEY=$NEW|" app.env`)
	testutil.FailErr(t, "approved sed", err)
	if out.Status != 0 {
		t.Fatalf("approved sed failed: status=%d program_id=%s", out.Status, out.ProgramID)
	}
	if len(h.checkpoints.reqs) == 0 {
		t.Fatalf("expected approval checkpoint request for managed sed, got 0")
	}
	sedReqBytes, err := json.Marshal(h.checkpoints.reqs)
	testutil.FailErr(t, "marshal sed approval reqs", err)
	sedReqJSON := string(sedReqBytes)
	sedScreen := hitl.PayloadAs[*hitl.SecretScreen](h.checkpoints.reqs[0].Payload)
	if sedScreen == nil || !sedScreen.Managed || !strings.HasPrefix(sedScreen.DestinationID, "file:/") || !strings.HasSuffix(sedScreen.DestinationID, "/app.env") || sedScreen.SourceTool != "sed" {
		t.Fatalf("unexpected sed approval SecretScreen: %+v", sedScreen)
	}
	if !strings.Contains(sedReqJSON, "OLD_KEY") || !strings.Contains(sedReqJSON, "NEW_KEY") {
		t.Fatalf("sed approval request missing managed secret names")
	}
	h.assertNoSecretExposure(t, sedReqJSON+"\n"+raw)

	// 2. Approved managed yq: inspect approval request & preview.
	h.checkpoints.reset(api.CheckpointStatusApproved)
	out, raw, err = h.run(t.Context(), `yq -i --arg old "$OLD" --arg v "$NEW" 'select(.database.password == $old) | .database.password = $v' config.yaml`)
	testutil.FailErr(t, "approved yq", err)
	if out.Status != 0 {
		t.Fatalf("approved yq failed: status=%d program_id=%s", out.Status, out.ProgramID)
	}
	if len(h.checkpoints.reqs) == 0 {
		t.Fatalf("expected approval checkpoint request for managed yq, got 0")
	}
	yqReqBytes, err := json.Marshal(h.checkpoints.reqs)
	testutil.FailErr(t, "marshal yq approval reqs", err)
	yqReqJSON := string(yqReqBytes)
	yqScreen := hitl.PayloadAs[*hitl.SecretScreen](h.checkpoints.reqs[0].Payload)
	if yqScreen == nil || !yqScreen.Managed || !strings.HasPrefix(yqScreen.DestinationID, "file:/") || !strings.HasSuffix(yqScreen.DestinationID, "/config.yaml") {
		t.Fatalf("unexpected yq approval SecretScreen: %+v", yqScreen)
	}
	if !strings.Contains(yqReqJSON, "OLD_KEY") || !strings.Contains(yqReqJSON, "NEW_KEY") {
		t.Fatalf("yq approval request missing managed secret names")
	}
	h.assertNoSecretExposure(t, yqReqJSON+"\n"+raw)

	// Positive controls on disk before screening: verify new values were written
	// verbatim (including decoded YAML scalar) and sentinel fragments are visible.
	envDisk, err := os.ReadFile(envPath)
	testutil.FailErr(t, "read app.env", err)
	if string(envDisk) != "API_KEY="+h.newVal+"\n" || !strings.Contains(string(envDisk), h.newFrag) {
		t.Fatalf("app.env disk positive control failed (len=%d)", len(envDisk))
	}
	yamlDisk, err := os.ReadFile(yamlPath)
	testutil.FailErr(t, "read config.yaml", err)
	if !strings.Contains(string(yamlDisk), h.newFrag) {
		t.Fatalf("config.yaml serialized bytes missing sentinel fragment (len=%d)", len(yamlDisk))
	}
	var decodedYAML struct {
		Database struct {
			Password string `yaml:"password"`
		} `yaml:"database"`
	}
	testutil.FailErr(t, "decode config.yaml", yaml.Unmarshal(yamlDisk, &decodedYAML))
	if decodedYAML.Database.Password != h.newVal {
		t.Fatalf("decoded config.yaml password mismatch (len=%d want=%d)", len(decodedYAML.Database.Password), len(h.newVal))
	}
}

func assertA13DeclinedCheckpoints(t *testing.T, h *a13Harness, declinedEnvPath, declinedYAMLPath, envSeed, yamlSeed string) {
	t.Helper()
	// 3. Declined checkpoint for managed sed: DeliveryWithheld for OLD and NEW,
	// zero handoffs to sink, zero writes.
	countDeliveries := func(ref string) (handedOff, withheld int) {
		t.Helper()
		hist, histErr := h.sec.Service.Uses(t.Context(), "proj-a13", ref, 0)
		testutil.FailErr(t, "uses for "+ref, histErr)
		for _, item := range hist.Items {
			switch item.Delivery {
			case secretcap.DeliveryHandedOff:
				handedOff++
			case secretcap.DeliveryWithheld:
				withheld++
			}
		}
		return handedOff, withheld
	}
	oldHandedBefore, oldWithheldBefore := countDeliveries(h.oldRef)
	newHandedBefore, newWithheldBefore := countDeliveries(h.newRef)

	h.checkpoints.reset(api.CheckpointStatusRejected)
	h.resolveCalls.Store(0)
	h.resolveOK.Store(0)
	out, raw, runErr := h.run(t.Context(), `sed -i "s|^API_KEY=$OLD$|API_KEY=$NEW|" declined.env`)
	if runErr == nil && out.Status == 0 {
		t.Fatalf("expected declined sed to fail, got status=0")
	}
	if h.resolveCalls.Load() != 1 || h.resolveOK.Load() != 0 {
		t.Fatalf("declined sed calls=%d ok=%d, want calls=1 ok=0 (host screened & withheld)", h.resolveCalls.Load(), h.resolveOK.Load())
	}
	oldHandedAfterSed, oldWithheldAfterSed := countDeliveries(h.oldRef)
	newHandedAfterSed, newWithheldAfterSed := countDeliveries(h.newRef)
	if oldHandedAfterSed != oldHandedBefore || oldWithheldAfterSed != oldWithheldBefore+1 {
		t.Fatalf("declined sed OLD delivery counts: handed %d->%d withheld %d->%d",
			oldHandedBefore, oldHandedAfterSed, oldWithheldBefore, oldWithheldAfterSed)
	}
	if newHandedAfterSed != newHandedBefore || newWithheldAfterSed != newWithheldBefore+1 {
		t.Fatalf("declined sed NEW delivery counts: handed %d->%d withheld %d->%d",
			newHandedBefore, newHandedAfterSed, newWithheldBefore, newWithheldAfterSed)
	}
	if len(h.checkpoints.reqs) == 0 {
		t.Fatalf("expected approval checkpoint request for declined sed, got 0")
	}
	declinedEnvAfter, err := os.ReadFile(declinedEnvPath)
	testutil.FailErr(t, "read declined.env", err)
	if string(declinedEnvAfter) != envSeed {
		t.Fatalf("declined.env mutated despite rejected checkpoint")
	}
	declinedSedReq, err := json.Marshal(h.checkpoints.reqs)
	testutil.FailErr(t, "marshal declined sed reqs", err)
	h.assertNoSecretExposure(t, string(declinedSedReq)+"\n"+raw)

	// 4. Declined checkpoint for managed yq: DeliveryWithheld for NEW,
	// zero handoffs to sink, zero writes.
	h.checkpoints.reset(api.CheckpointStatusRejected)
	h.resolveCalls.Store(0)
	h.resolveOK.Store(0)
	out, raw, runErr = h.run(t.Context(), `yq -i --arg v "$NEW" '.database.password = $v' declined.yaml`)
	if runErr == nil && out.Status == 0 {
		t.Fatalf("expected declined yq to fail, got status=0")
	}
	if h.resolveCalls.Load() != 1 || h.resolveOK.Load() != 0 {
		t.Fatalf("declined yq calls=%d ok=%d, want calls=1 ok=0 (host screened & withheld)", h.resolveCalls.Load(), h.resolveOK.Load())
	}
	newHandedAfterYQ, newWithheldAfterYQ := countDeliveries(h.newRef)
	if newHandedAfterYQ != newHandedAfterSed || newWithheldAfterYQ != newWithheldAfterSed+1 {
		t.Fatalf("declined yq NEW delivery counts: handed %d->%d withheld %d->%d",
			newHandedAfterSed, newHandedAfterYQ, newWithheldAfterSed, newWithheldAfterYQ)
	}
	if len(h.checkpoints.reqs) == 0 {
		t.Fatalf("expected approval checkpoint request for declined yq, got 0")
	}
	declinedYAMLAfter, err := os.ReadFile(declinedYAMLPath)
	testutil.FailErr(t, "read declined.yaml", err)
	if string(declinedYAMLAfter) != yamlSeed {
		t.Fatalf("declined.yaml mutated despite rejected checkpoint")
	}
	declinedYQReq, err := json.Marshal(h.checkpoints.reqs)
	testutil.FailErr(t, "marshal declined yq reqs", err)
	h.assertNoSecretExposure(t, string(declinedYQReq)+"\n"+raw)
}

func assertA13PostReinitReadsAndReceipts(t *testing.T, h *a13Harness) {
	t.Helper()
	// 5. Service and executor reinitialization against the same durable DB/vault.
	reinitSvc := secretcap.NewWithStore(h.secDB, h.secVault, nil)
	reinitSvc.SetFingerprinter(h.secFP)
	uses, err := reinitSvc.Uses(t.Context(), "proj-a13", h.newRef, 0)
	testutil.FailErr(t, "reinit uses", err)
	handedOff := 0
	for _, item := range uses.Items {
		if item.Delivery == secretcap.DeliveryHandedOff {
			handedOff++
		}
	}
	if handedOff < 2 {
		t.Fatalf("expected >=2 durable DeliveryHandedOff receipts after reinit, got %d", handedOff)
	}
	usesJSON, err := json.Marshal(uses)
	testutil.FailErr(t, "marshal durable uses", err)
	h.assertNoSecretExposure(t, string(usesJSON))

	// Reinitialize screening matcher + executor wired to the reinitialized service,
	// run startup Reconcile to restore durable screening evidence, and wire the
	// production captureprojection.Projector onto ProgramRuntime (same boundary
	// wired in app/build_tools.go) — zero test-side masking.
	testutil.FailErr(t, "reconcile after reinit", reinitSvc.Reconcile(t.Context()))
	if !reinitSvc.Protects("proj-a13", h.newVal) {
		t.Fatalf("reinitialized service lost protection for written secret")
	}
	freshMatcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "fresh matcher", err)
	freshMatcher.SetFingerprinter(h.secFP)
	freshMatcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		managed := reinitSvc.DurableScreeningValues("proj-a13")
		out := make([]secretmatch.HarvestedValue, 0, len(managed))
		for _, v := range managed {
			out = append(out, secretmatch.HarvestedValue{
				Name: v.Name, Container: v.Origin, Secret: v.Secret,
				Fingerprint: h.secFP.Fingerprint(v.Secret), RuleID: v.RuleID,
				Title: v.Title, Source: v.Source, Retired: v.Retired, NonDisclosable: true,
			})
		}
		return out
	})
	reinitExec := toolexecution.NewExecutor(
		toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(h.fixture.Boundary), nil),
		h.fixture.Runtime.Registry,
		"fixture",
	)
	reinitExec.Secrets.SetSecretMatcher(freshMatcher)
	reinitExec.Secrets.SetSecretResolver(reinitSvc)
	reinitExec.Network.SetEgressPostureSource(func(string) gate.Posture { return gate.PostureBalanced })
	reinitExec.Approvals.SetCheckpointManager(t.Context(), &a13CheckpointMgr{status: api.CheckpointStatusApproved}, nil)
	h.fixture.Runtime.Executor = reinitExec
	reinitProjector := captureprojection.New(freshMatcher, reinitSvc.RememberProjectValues)
	reinitProjector.SetManagedSecretGeneration(reinitSvc.ScreeningGeneration)
	h.fixture.Runtime.Projector = reinitProjector

	// Positive control: nonsecret sed and yq reads through the exact same
	// reinitialized runtime + projector succeed and return exact nonsecret data.
	plainEnvPath := filepath.Join(h.fixture.Dir, "plain.env")
	plainYAMLPath := filepath.Join(h.fixture.Dir, "plain.yaml")
	testutil.FailErr(t, "seed plain.env", os.WriteFile(plainEnvPath, []byte("APP_NAME=painted-wolf-demo\n"), 0o600))
	testutil.FailErr(t, "seed plain.yaml", os.WriteFile(plainYAMLPath, []byte("app:\n  name: painted-wolf-demo\n"), 0o600))
	for _, tc := range []struct {
		cmd  string
		want string
	}{
		{cmd: `sed -n '1p' plain.env`, want: "APP_NAME=painted-wolf-demo\n"},
		{cmd: `yq -r '.app.name' plain.yaml`, want: "painted-wolf-demo\n"},
	} {
		plainOut, _, plainErr := h.run(t.Context(), tc.cmd)
		testutil.FailErr(t, "positive nonsecret read "+tc.cmd, plainErr)
		if plainOut.Status != 0 || plainOut.Stdout != tc.want {
			t.Fatalf("positive nonsecret read %q: status=%d stdout=%q want=%q", tc.cmd, plainOut.Status, plainOut.Stdout, tc.want)
		}
	}

	// Actual post-reinit secret reads through production capture screening:
	// verify delivered stdout, advertised $output spill files, newly persisted
	// SQL invocation receipts, and decoded retention stream bodies contain zero
	// plaintext secret values or unescaped sentinel fragments.
	for _, readCmd := range []string{
		`sed -n '1p' app.env`,
		`yq -r '.database.password' config.yaml`,
	} {
		assertA13ScreenedPostReinitRead(t, h, readCmd)
	}
}

func assertA13ScreenedPostReinitRead(t *testing.T, h *a13Harness, readCmd string) {
	t.Helper()
	readOut, readRaw, readErr := h.run(t.Context(), readCmd)
	testutil.FailErr(t, "post-reinit read "+readCmd, readErr)
	if readOut.Status != 0 {
		t.Fatalf("post-reinit read %q failed: status=%d program_id=%s", readCmd, readOut.Status, readOut.ProgramID)
	}
	if readOut.ProgramID == "" {
		t.Fatalf("post-reinit read %q returned empty program_id", readCmd)
	}
	if strings.TrimSpace(readOut.Stdout) == "" {
		t.Fatalf("post-reinit read %q returned empty stdout; expected masked output", readCmd)
	}
	h.assertNoSecretExposure(t, readRaw)

	retention, retErr := invocation.NewProgramOutputRetention(
		t.Context(), h.fixture.Recorder, h.fixture.Runtime.Blobs, h.fixture.Session, h.fixture.OutputDir, a13RetentionResources{},
	)
	testutil.FailErr(t, "open retention reader", retErr)

	stdoutFilesChecked := 0
	for _, outDesc := range readOut.Outputs {
		if outDesc.Stream != "stdout" {
			continue
		}
		if !strings.HasPrefix(outDesc.OutputPath, "$output/") {
			t.Fatalf("post-reinit read %q stdout output_path %q missing $output/ prefix", readCmd, outDesc.OutputPath)
		}
		rel := strings.TrimPrefix(outDesc.OutputPath, "$output/")
		spillPath := filepath.Join(h.fixture.OutputDir, filepath.FromSlash(rel))
		spillBytes, spillErr := os.ReadFile(spillPath)
		testutil.FailErr(t, "read retained stdout "+outDesc.OutputPath, spillErr)
		if len(spillBytes) == 0 {
			t.Fatalf("retained stdout %s is empty", outDesc.OutputPath)
		}
		h.assertNoSecretExposure(t, string(spillBytes))

		if outDesc.Ref == "" {
			t.Fatalf("post-reinit read %q stdout descriptor missing retention ref", readCmd)
		}
		reader, openErr := retention.Open(t.Context(), h.fixture.Session, readOut.ProgramID, outDesc.Ref)
		testutil.FailErr(t, "open decoded retention stream "+outDesc.Ref, openErr)
		retainedBytes, readRetErr := io.ReadAll(reader.Reader)
		closeErr := reader.Reader.Close()
		testutil.FailErr(t, "read decoded retention stream "+outDesc.Ref, readRetErr)
		testutil.FailErr(t, "close decoded retention stream "+outDesc.Ref, closeErr)
		if len(retainedBytes) == 0 {
			t.Fatalf("decoded retention stream %s is empty", outDesc.Ref)
		}
		if string(retainedBytes) != string(spillBytes) {
			t.Fatalf("decoded retention stream %s diverged from screened stdout file (ret_len=%d file_len=%d)",
				outDesc.Ref, len(retainedBytes), len(spillBytes))
		}
		h.assertNoSecretExposure(t, string(retainedBytes))
		stdoutFilesChecked++
	}
	if stdoutFilesChecked == 0 {
		t.Fatalf("post-reinit read %q checked 0 stdout output files (outputs=%d)", readCmd, len(readOut.Outputs))
	}

	// Inspect the newly persisted SQL invocation receipt and page for this read.
	proj, projErr := h.fixture.Recorder.ProjectProgram(t.Context(), h.fixture.Session, readOut.ProgramID, 16)
	testutil.FailErr(t, "project persisted read program "+readOut.ProgramID, projErr)
	if proj.Program.ID != readOut.ProgramID || proj.ExecutedChildren < 1 {
		t.Fatalf("persisted program projection for %q incomplete: id=%q children=%d",
			readCmd, proj.Program.ID, proj.ExecutedChildren)
	}
	projJSON, marshalErr := json.Marshal(proj)
	testutil.FailErr(t, "marshal persisted projection", marshalErr)
	h.assertNoSecretExposure(t, string(projJSON))

	page, pageErr := h.fixture.Recorder.ReadProgramPage(t.Context(), h.fixture.Session, readOut.ProgramID, "", 50)
	testutil.FailErr(t, "read persisted program page "+readOut.ProgramID, pageErr)
	if page.Program.ID != readOut.ProgramID {
		t.Fatalf("persisted program page id=%q want=%q", page.Program.ID, readOut.ProgramID)
	}
	pageJSON, marshalErr := json.Marshal(page)
	testutil.FailErr(t, "marshal persisted page", marshalErr)
	h.assertNoSecretExposure(t, string(pageJSON))
}
