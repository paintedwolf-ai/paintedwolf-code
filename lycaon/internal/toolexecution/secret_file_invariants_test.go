package toolexecution

import (
	"bytes"
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/secretspan"
	"github.com/lycaon/lycaon/internal/testsecret"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type invariantCheckpointMgr struct {
	hitl.CheckpointManager
	status api.CheckpointStatus
	result *hitl.DecisionResult
	req    hitl.CheckpointRequest
	err    error
}

func (m *invariantCheckpointMgr) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.req = req
	if m.err != nil {
		return nil, m.err
	}
	return &hitl.CheckpointResponse{CheckpointID: "chk-invariant", Status: api.CheckpointStatusPending}, nil
}

func (m *invariantCheckpointMgr) PollCheckpoint(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	resp := &hitl.CheckpointResponse{CheckpointID: checkpointID, Status: m.status, Result: m.result}
	if m.status != api.CheckpointStatusPending {
		resp.ResolvedBy = authzledger.ResolvedByHuman
	}
	return resp, nil
}

func (m *invariantCheckpointMgr) ListPendingForParent(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}

// File releases follow posture, scope, and existing grants.
func runInvariant1Case1A(t *testing.T, service *secretcap.Service, m *secretmatch.Matcher, chatSecretRef, chatSecretVal string) {
	for _, posture := range []gate.Posture{gate.PostureBalanced, gate.PostureLight} {
		t.Run(string(posture)+"_chat_secret_silent", func(t *testing.T) {
			recorder := &capabilityRecorder{}
			exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
			exec.Secrets.SetSecretMatcher(m)
			exec.Approvals.SetAuthzRecorder(recorder)
			exec.Network.SetEgressPostureSource(func(string) gate.Posture { return posture })

			exec.Secrets.secretResolver = service.Resolve

			reg := tools.NewDefaultRegistry()
			var handledArgs map[string]any
			testutil.FailErr(t, "reg write", reg.RegisterDefinition(tools.Definition{Meta: tools.ToolMeta{Name: "write", ArgsSchema: map[string]any{"type": "object"}}, Contract: catalogContract(t, "write"), Handler: func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
				handledArgs = args
				return "ok", nil
			}}))
			exec.Metadata.registry = reg

			tc := tools.ToolContext{
				Identity: tools.InvocationIdentity{ProjectID: "proj-1",
					SessionID:       "sess-1",
					ParentSessionID: "root-1",
					ToolCallID:      "tc-1"},
				Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: "/workspace", IsPrimary: true}},
					ActiveRootID: "r1"},
			}
			args := map[string]any{"path": ".env", "content": "TOKEN=" + chatSecretRef + "\n"}

			_, err := exec.Invoke(context.Background(), "write", args, tc)
			testutil.FailErr(t, "invoke write with chat secret", err)

			if handledArgs["content"] != "TOKEN="+chatSecretVal+"\n" {
				t.Fatalf("handler got content %v, want resolved bytes", handledArgs["content"])
			}
			if len(recorder.records) != 1 {
				t.Fatalf("ledger records = %d, want 1", len(recorder.records))
			}
			rec := recorder.records[0]
			if rec.Action != authzledger.ActionSecretChatLocalRelease {
				t.Fatalf("action = %v, want ActionSecretChatLocalRelease", rec.Action)
			}
			if rec.Outcome != authzledger.OutcomeAllowed {
				t.Fatalf("outcome = %v, want OutcomeAllowed", rec.Outcome)
			}
		})
	}
}

func runInvariant1Case1B(t *testing.T, service *secretcap.Service, m *secretmatch.Matcher, chatSecretRef, chatSecretVal, projSecretRef, projSecretVal string) {
	cases := map[string]struct {
		posture       gate.Posture
		chatGenerated bool
		ref           string
		val           string
	}{
		"strict_posture": {
			posture:       gate.PostureStrict,
			chatGenerated: true,
			ref:           chatSecretRef,
			val:           chatSecretVal,
		},
		"non_chat_secret": {
			posture:       gate.PostureBalanced,
			chatGenerated: false,
			ref:           projSecretRef,
			val:           projSecretVal,
		},
	}
	for name, tcCase := range cases {
		t.Run(name, func(t *testing.T) {

			{
				recorder := &capabilityRecorder{}
				mgr := &invariantCheckpointMgr{status: api.CheckpointStatusApproved}
				exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
				exec.Secrets.SetSecretMatcher(m)
				exec.Approvals.SetAuthzRecorder(recorder)
				exec.Network.SetEgressPostureSource(func(string) gate.Posture { return tcCase.posture })
				exec.Approvals.SetCheckpointManager(t.Context(), mgr, nil)

				exec.Secrets.secretResolver = service.Resolve

				reg := tools.NewDefaultRegistry()
				var handledArgs map[string]any
				testutil.FailErr(t, "reg write", reg.RegisterDefinition(tools.Definition{Meta: tools.ToolMeta{Name: "write", ArgsSchema: map[string]any{"type": "object"}}, Contract: catalogContract(t, "write"), Handler: func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
					handledArgs = args
					return "ok", nil
				}}))
				exec.Metadata.registry = reg

				tc := tools.ToolContext{
					Identity: tools.InvocationIdentity{ProjectID: "proj-1",
						SessionID:       "sess-1",
						ParentSessionID: "root-1",
						ToolCallID:      "tc-1"},
					Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: "/workspace", IsPrimary: true}},
						ActiveRootID: "r1"},
				}
				args := map[string]any{"path": ".env", "content": "TOKEN=" + tcCase.ref + "\n"}

				_, err := exec.Invoke(context.Background(), "write", args, tc)
				testutil.FailErr(t, "invoke write under approval", err)

				if mgr.req.Kind != api.CheckpointKindToolApproval {
					t.Fatalf("checkpoint kind = %v, want ToolApproval", mgr.req.Kind)
				}
				if hitl.PayloadAs[*hitl.SecretScreen](mgr.req.Payload) == nil {
					t.Fatalf("checkpoint missing SecretScreen: %+v", mgr.req)
				}
				if hitl.PayloadAs[*hitl.SecretScreen](mgr.req.Payload).DestinationKind != secretmatch.DestinationFile {
					t.Fatalf("destination kind = %v, want file", hitl.PayloadAs[*hitl.SecretScreen](mgr.req.Payload).DestinationKind)
				}
				if hitl.PayloadAs[*hitl.SecretScreen](mgr.req.Payload).DestinationID != "file:.env" {
					t.Fatalf("destination id = %v, want file:.env", hitl.PayloadAs[*hitl.SecretScreen](mgr.req.Payload).DestinationID)
				}
				if handledArgs["content"] != "TOKEN="+tcCase.val+"\n" {
					t.Fatalf("handler got content %v, want resolved bytes", handledArgs["content"])
				}
			}

			{
				recorder := &capabilityRecorder{}
				mgr := &invariantCheckpointMgr{status: api.CheckpointStatusRejected}
				exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
				exec.Secrets.SetSecretMatcher(m)
				exec.Approvals.SetAuthzRecorder(recorder)
				exec.Network.SetEgressPostureSource(func(string) gate.Posture { return tcCase.posture })
				exec.Approvals.SetCheckpointManager(t.Context(), mgr, nil)

				exec.Secrets.secretResolver = service.Resolve

				var writeCalled bool
				reg := tools.NewDefaultRegistry()
				testutil.FailErr(t, "reg write", reg.RegisterDefinition(tools.Definition{Meta: tools.ToolMeta{Name: "write", ArgsSchema: map[string]any{"type": "object"}}, Contract: catalogContract(t, "write"), Handler: func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
					writeCalled = true
					return "ok", nil
				}}))
				exec.Metadata.registry = reg

				tc := tools.ToolContext{
					Identity: tools.InvocationIdentity{ProjectID: "proj-1",
						SessionID:       "sess-1",
						ParentSessionID: "root-1",
						ToolCallID:      "tc-1"},
					Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: "/workspace", IsPrimary: true}},
						ActiveRootID: "r1"},
				}
				args := map[string]any{"path": ".env", "content": "TOKEN=" + tcCase.ref + "\n"}

				_, err := exec.Invoke(context.Background(), "write", args, tc)
				if err == nil {
					t.Fatal("expected write rejection, got nil err")
				}
				if writeCalled {
					t.Fatal("handler was invoked despite user rejection")
				}
			}
		})
	}
}

func runInvariant1Case1C(t *testing.T, service *secretcap.Service, m *secretmatch.Matcher, projSecretRef, projSecretVal string) {
	t.Run("grant_covered_skips_card", func(t *testing.T) {
		recorder := &capabilityRecorder{}
		mgr := &invariantCheckpointMgr{status: api.CheckpointStatusPending}
		exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
		exec.Secrets.SetSecretMatcher(m)
		exec.Approvals.SetAuthzRecorder(recorder)
		exec.Network.SetEgressPostureSource(func(string) gate.Posture { return gate.PostureStrict })
		exec.Approvals.SetCheckpointManager(t.Context(), mgr, nil)

		exec.Secrets.secretResolver = func(_ context.Context, canonical map[string]any, access secretcap.ResolveContext) (*secretcap.Resolution, error) {
			res, err := service.Resolve(t.Context(), canonical, access)
			if err != nil {
				return nil, err
			}
			recipient := secretmatch.Recipient{
				ID: "file:.env", Label: "Local file: .env", Surface: secretmatch.SurfaceFile, Kind: secretmatch.DestinationFile,
			}
			known, _ := res.Matches(m, func(string) bool { return true })
			res.ApproveRelease(secretcap.Release{Fingerprints: secretmatch.Fingerprints(known), Recipients: []secretmatch.Recipient{recipient}})
			return res, nil
		}

		reg := tools.NewDefaultRegistry()
		var handledArgs map[string]any
		testutil.FailErr(t, "reg write", reg.RegisterDefinition(tools.Definition{Meta: tools.ToolMeta{Name: "write", ArgsSchema: map[string]any{"type": "object"}}, Contract: catalogContract(t, "write"), Handler: func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
			handledArgs = args
			return "ok", nil
		}}))
		exec.Metadata.registry = reg

		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: "proj-1",
				SessionID:       "sess-1",
				ParentSessionID: "root-1",
				ToolCallID:      "tc-1"},
			Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: "/workspace", IsPrimary: true}},
				ActiveRootID: "r1"},
		}
		args := map[string]any{"path": ".env", "content": "TOKEN=" + projSecretRef + "\n"}

		_, err := exec.Invoke(context.Background(), "write", args, tc)
		testutil.FailErr(t, "invoke write with grant-covered secret", err)

		if handledArgs["content"] != "TOKEN="+projSecretVal+"\n" {
			t.Fatalf("handler got content %v, want resolved bytes", handledArgs["content"])
		}
		if mgr.req.Kind != "" {
			t.Fatalf("checkpoint was requested unexpectedly: %+v", mgr.req)
		}
	})
}

func TestInvariant1_PostureGatingAndGrantRulesForFileSecrets(t *testing.T) {
	fixture := testsecret.New(t, "proj-1", "root-1", "sess-1")
	const chatSecretVal = "chat-super-secret-token-12345678"

	const projSecretVal = "proj-super-secret-token-87654321"
	chatSecretRef := fixture.Put(t, "chat token", chatSecretVal, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	projSecretRef := fixture.Put(t, "project token", projSecretVal, secretcap.ScopeProject, secretcap.OriginGenerated).Reference

	m, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "BuildMatcher", err)
	fp, err := secretmatch.NewFingerprinter(bytes.Repeat([]byte{0x5a}, 32))
	testutil.FailErr(t, "fingerprinter", err)
	m.SetFingerprinter(fp)
	m.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{
			{
				Name: "chat token", Container: "managed secret", Secret: chatSecretVal,
				RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
				Source: secretmatch.SourceRememberedMatch, Reference: chatSecretRef, NonDisclosable: true,
			},
			{
				Name: "project token", Container: "managed secret", Secret: projSecretVal,
				RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
				Source: secretmatch.SourceRememberedMatch, Reference: projSecretRef, NonDisclosable: true,
			},
		}
	})

	runInvariant1Case1A(t, fixture.Service, m, chatSecretRef, chatSecretVal)
	runInvariant1Case1B(t, fixture.Service, m, chatSecretRef, chatSecretVal, projSecretRef, projSecretVal)
	runInvariant1Case1C(t, fixture.Service, m, projSecretRef, projSecretVal)
}

// the review diff masks Before and After to reference tokens with
// no raw credential bytes, and approval substitutes resolved bytes before commit.
func TestInvariant2_SymmetricValueFreeWireDiffAndSpanTableRestoration(t *testing.T) {
	fixture := testsecret.New(t, "proj-1", "root-1", "sess-1")
	const oldSecretVal = "old-secret-raw-value-99999"
	const newSecretVal = "new-secret-raw-value-88888"
	oldSecretRef := fixture.Put(t, "old secret", oldSecretVal, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	newSecretRef := fixture.Put(t, "new secret", newSecretVal, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	res := fixture.Resolve(t, map[string]any{"old": oldSecretRef, "new": newSecretRef})

	beforeRaw := "API_KEY=" + oldSecretVal + "\nOTHER=1\n"
	afterRaw := "API_KEY=" + newSecretVal + "\nOTHER=1\n"

	maskedBefore := res.ReferenceEchoes(beforeRaw)
	maskedAfter := res.ReferenceEchoes(afterRaw)

	exposure.Absent(t, maskedBefore, oldSecretVal)
	if !strings.Contains(maskedBefore, oldSecretRef) {
		t.Fatal("maskedBefore does not contain old secret reference token")
	}
	exposure.Absent(t, maskedAfter, newSecretVal)
	if !strings.Contains(maskedAfter, newSecretRef) {
		t.Fatal("maskedAfter does not contain new secret reference token")
	}

	// The user approved the masked diff (which contains newSecretRef)
	approvedText := "API_KEY=" + newSecretRef + "\nOTHER=1\n"
	diskBytes, err := res.Substitute(approvedText)
	testutil.FailErr(t, "Substitute", err)

	if diskBytes != afterRaw {
		t.Fatalf("substituted disk bytes = %q, want %q", diskBytes, afterRaw)
	}

	const unknownRef = "{{paintedwolf-secret:00000000-0000-0000-0000-000000000000}}"
	_, err = res.Substitute("KEY=" + unknownRef)
	if !errors.Is(err, secretcap.ErrValueMissing) {
		t.Fatalf("substitute unknown ref err = %v, want ErrValueMissing", err)
	}
}

// Slot-level resolution and batch operations.
// File tools resolve only in declared secret_reference_args; non-target slots are not resolved.
// Command surface resolves across all argument trees (command, env, stdin).
// replace_lines resolves new_content across operations array.
// jq_edit vars map safely binds secrets via gojq variable binding.
func TestInvariant3_SlotLevelResolutionAndBatchOperations(t *testing.T) {
	const secretRef = "{{paintedwolf-secret:55555555-5555-5555-5555-555555555555}}"

	// Paths remain literal even when they contain reference syntax.
	writeContract := catalogContract(t, "write")
	if !writeContract.SecretReferenceSurface.IsFile() {
		t.Fatalf("write contract surface = %v, want file", writeContract.SecretReferenceSurface)
	}
	if len(writeContract.SecretReferenceArgs) != 1 || writeContract.SecretReferenceArgs[0] != "content" {
		t.Fatalf("write secret_reference_args = %v, want [content]", writeContract.SecretReferenceArgs)
	}

	use := secretcap.ReferenceUseInSlots(map[string]any{
		"path":    secretRef,
		"content": "literal plain text",
	}, writeContract.SecretReferenceArgs)
	if use.Complete {
		t.Fatal("ReferenceUseInSlots reported complete reference in non-declared slot 'path'")
	}

	use = secretcap.ReferenceUseInSlots(map[string]any{
		"path":    "normal.txt",
		"content": "TOKEN=" + secretRef,
	}, writeContract.SecretReferenceArgs)
	if !use.Complete {
		t.Fatal("ReferenceUseInSlots did not detect complete reference in declared slot 'content'")
	}

	// Commands permit references throughout their arguments.
	cmdContract := catalogContract(t, "command")
	if len(cmdContract.SecretReferenceArgs) != 0 {
		t.Fatalf("command must not restrict slots: got %v", cmdContract.SecretReferenceArgs)
	}
	use = secretcap.ReferenceUseInSlots(map[string]any{
		"env": map[string]any{"API_KEY": secretRef},
	}, cmdContract.SecretReferenceArgs)
	if !use.Complete {
		t.Fatal("command must resolve references in env")
	}

	// Batched line edits declare nested content slots.
	replaceContract := catalogContract(t, "replace_lines")
	use = secretcap.ReferenceUseInSlots(map[string]any{
		"operations": []any{
			map[string]any{
				"start_line":  1,
				"end_line":    1,
				"new_content": "KEY=" + secretRef,
			},
		},
	}, replaceContract.SecretReferenceArgs)
	if !use.Complete {
		t.Fatal("replace_lines did not detect reference in operations.*.new_content")
	}

	// JSON edit variables are declared reference slots.
	jqContract := catalogContract(t, "jq_edit")
	use = secretcap.ReferenceUseInSlots(map[string]any{
		"path":  "config.json",
		"query": ".api_key = $secret",
		"vars":  map[string]any{"secret": secretRef},
	}, jqContract.SecretReferenceArgs)
	if !use.Complete {
		t.Fatal("jq_edit did not detect reference in vars.*")
	}
	// path and query do not resolve references
	use = secretcap.ReferenceUseInSlots(map[string]any{
		"path":  secretRef,
		"query": secretRef,
	}, jqContract.SecretReferenceArgs)
	if use.Complete {
		t.Fatal("jq_edit must not resolve references in path or query")
	}
}

// line-oriented file tools reject secret values containing
// newlines or NUL bytes with SECRET_REFERENCE_VALUE_UNSAFE before any card.
func TestInvariant4_UnsafeRawValueRejection(t *testing.T) {
	for _, unsafeVal := range []string{
		"has\nnewline",
		"has\rreturn",
		"has\x00null",
	} {
		fixture := testsecret.New(t, "proj-1", "root-1", "sess-1")
		secretRef := fixture.Put(t, "unsafe secret", unsafeVal, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
		res := fixture.Resolve(t, map[string]any{"content": secretRef})
		if !res.HasUnsafeFileBytes() {
			t.Fatalf("HasUnsafeFileBytes failed for value %q", unsafeVal)
		}

		exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
		exec.Secrets.secretResolver = fixture.Service.Resolve
		for _, tool := range []string{"write", "edit", "replace_lines"} {
			contract := catalogContract(t, tool)
			slot := "content"
			if len(contract.SecretReferenceArgs) > 0 {
				slot = contract.SecretReferenceArgs[0]
			}
			args := map[string]any{slot: secretRef}
			tc := tools.ToolContext{
				Identity:   tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1", ParentSessionID: "root-1"},
				Invocation: tools.Invocation{Contract: contract},
			}
			_, _, _, err := exec.applyPreInvokeBoundary(context.Background(), tool, "implement", args, tc)
			if err == nil {
				t.Fatalf("%s accepted unsafe value %q", tool, unsafeVal)
			}
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) {
				t.Fatalf("%s err = %v, want *ToolReject", tool, err)
			}
			if reject.Code != policycode.SecretReferenceValueUnsafe {
				t.Fatalf("%s reject code = %q, want SECRET_REFERENCE_VALUE_UNSAFE", tool, reject.Code)
			}
		}
	}
}

// resolve_secret_references: false keeps reference tokens literal
// and skips resolution, malformed-token checks, and secret screening
// across both scalar and nested secret-reference slots.
func TestInvariant5_ExplicitLiteralTokenOptOut(t *testing.T) {
	const malformedRef = "{{paintedwolf-secret:[REDACTED]}}"
	const secretValue = "secret-value"

	fixture := testsecret.New(t, "proj-1", "root-1", "sess-1")
	reference := fixture.Put(t, "literal test", secretValue, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	resolution := fixture.Resolve(t, map[string]any{"content": reference})

	exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
	exec.Secrets.secretResolver = fixture.Service.Resolve

	makeArgs := func(tool, val string, optOut bool) map[string]any {
		var args map[string]any
		switch tool {
		case "write":
			args = map[string]any{"content": val}
		case "edit":
			args = map[string]any{"old_string": "before", "new_string": val}
		case "replace_lines":
			args = map[string]any{"operations": []any{map[string]any{"start_line": 1, "end_line": 1, "new_content": val}}}
		case "jq_edit":
			args = map[string]any{"vars": map[string]any{"token": val}}
		default:
			t.Fatalf("unexpected tool %q", tool)
		}
		if optOut {
			args["resolve_secret_references"] = false
		}
		return args
	}
	readSlot := func(tool string, args map[string]any) string {
		switch tool {
		case "write":
			v, _ := args["content"].(string)
			return v
		case "edit":
			v, _ := args["new_string"].(string)
			return v
		case "replace_lines":
			ops, _ := args["operations"].([]any)
			if len(ops) == 0 {
				return ""
			}
			op, _ := ops[0].(map[string]any)
			v, _ := op["new_content"].(string)
			return v
		case "jq_edit":
			vars, _ := args["vars"].(map[string]any)
			v, _ := vars["token"].(string)
			return v
		default:
			t.Fatalf("unexpected tool %q", tool)
			return ""
		}
	}

	for _, tool := range []string{"write", "edit", "replace_lines", "jq_edit"} {
		contract := catalogContract(t, tool)
		tc := tools.ToolContext{
			Identity:   tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-1", ParentSessionID: "root-1"},
			Invocation: tools.Invocation{Contract: contract},
		}

		// Positive control: with resolution enabled, the real slot resolves the managed reference.
		enabledArgs := makeArgs(tool, reference, false)
		resolved, err := exec.Secrets.resolveSecretReferences(context.Background(), tool, enabledArgs, tc)
		testutil.FailErr(t, tool+" resolve enabled", err)
		if gotVal := readSlot(tool, resolved.Arguments); gotVal != secretValue {
			t.Fatalf("%s enabled slot = %q, want %q", tool, gotVal, secretValue)
		}

		// Opt-out with complete reference preserves the literal token untouched.
		optOutArgs := makeArgs(tool, reference, true)
		got, err := exec.Secrets.resolveSecretReferences(context.Background(), tool, optOutArgs, tc)
		testutil.FailErr(t, tool+" resolve with opt-out", err)
		if gotVal := readSlot(tool, got.Arguments); gotVal != reference {
			t.Fatalf("%s opt-out slot = %q, want literal %q", tool, gotVal, reference)
		}

		// Negative control: with resolution enabled, a malformed token in the real slot fails.
		malformedEnabled := makeArgs(tool, malformedRef, false)
		if _, err := exec.Secrets.resolveSecretReferences(context.Background(), tool, malformedEnabled, tc); !errors.Is(err, errSecretReferenceMalformed) {
			t.Fatalf("%s malformed without opt-out err = %v, want errSecretReferenceMalformed", tool, err)
		}

		// Opt-out with malformed reference skips malformed-token rejection and keeps text literal.
		malformedOptOut := makeArgs(tool, malformedRef, true)
		got, err = exec.Secrets.resolveSecretReferences(context.Background(), tool, malformedOptOut, tc)
		testutil.FailErr(t, tool+" resolve malformed with opt-out", err)
		if gotVal := readSlot(tool, got.Arguments); gotVal != malformedRef {
			t.Fatalf("%s malformed opt-out slot = %q, want %q", tool, gotVal, malformedRef)
		}

		screenTC := tools.ToolContext{
			Invocation: tools.Invocation{Contract: contract},
			Effects:    tools.InvocationEffects{Secrets: resolution},
		}
		if err := exec.Secrets.screenFileSecrets(context.Background(), tool, optOutArgs, screenTC); err != nil {
			t.Fatalf("%s: screenFileSecrets failed with opt-out: %v", tool, err)
		}
	}
}

// Screener and editor highlighting.
// Files on disk containing resolved secrets are scanned by the screener:
// - Live secret -> StateTracked (reference populated).
// - Rotated or revoked secret -> StateRetired (reference empty).
// - Another chat's live secret -> StateTracked, without a reference.
// - Unmanaged secret -> StateDetected.
func TestInvariant6_ScreenerAndEditorHighlighting(t *testing.T) {
	const liveVal = "live-stripe-api-key-123456789"
	const liveRef = "{{paintedwolf-secret:88888888-8888-8888-8888-888888888888}}"
	const retiredVal = "retired-stripe-api-key-987654321"
	const otherChatVal = "other-chat-stripe-api-key-24680"

	m, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "BuildMatcher", err)
	m.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{
			{
				Name: "other chat key", Container: "managed secret", Secret: otherChatVal,
				RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
				Source: secretmatch.SourceRememberedMatch, NonDisclosable: true,
			},
			{
				Name: "live key", Container: "managed secret", Secret: liveVal,
				RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
				Source: secretmatch.SourceRememberedMatch, Reference: liveRef, NonDisclosable: true,
			},
			{
				Name: "retired key", Container: "managed secret", Secret: retiredVal,
				RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
				Source: secretmatch.SourceRememberedMatch, Retired: true, NonDisclosable: true,
			},
		}
	})

	screener := secretspan.New(m)
	fileContent := "LIVE=" + liveVal + "\nRETIRED=" + retiredVal + "\nOTHER=" + otherChatVal + "\n"

	res := screener.Screen(context.Background(), fileContent)
	if res == nil || len(res.Spans) != 3 {
		t.Fatalf("spans = %+v, want 3 spans", res)
	}

	liveSpan := res.Spans[0]
	if liveSpan.State != secretspan.StateTracked || liveSpan.Reference != liveRef {
		t.Fatalf("live span = %+v, want StateTracked with %s", liveSpan, liveRef)
	}

	retiredSpan := res.Spans[1]
	if retiredSpan.State != secretspan.StateRetired || retiredSpan.Reference != "" {
		t.Fatalf("retired span = %+v, want StateRetired with empty reference", retiredSpan)
	}

	otherChatSpan := res.Spans[2]
	if otherChatSpan.State != secretspan.StateTracked || otherChatSpan.Reference != "" {
		t.Fatalf("other chat span = %+v, want StateTracked without a reference", otherChatSpan)
	}
}

// reading or projecting a file masks live secrets to reference
// tokens and retired or revoked secrets to [REDACTED].
func TestInvariant7_OutboundReadMasking(t *testing.T) {
	const liveVal = "live-database-password-val-abc123"
	const liveRef = "{{paintedwolf-secret:aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa}}"
	const retiredVal = "retired-database-password-val-xyz789"

	m, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "BuildMatcher", err)
	m.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{
			{
				Name: "live db pass", Container: "managed secret", Secret: liveVal,
				RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
				Source: secretmatch.SourceRememberedMatch, Reference: liveRef, NonDisclosable: true,
			},
			{
				Name: "retired db pass", Container: "managed secret", Secret: retiredVal,
				RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
				Source: secretmatch.SourceRememberedMatch, Retired: true, NonDisclosable: true,
			},
		}
	})

	input := "DB_PASS=" + liveVal + "\nOLD_PASS=" + retiredVal + "\nPORT=5432\n"

	projected, replacements := m.ProjectLabeledWhere(context.Background(), "", input, func(secretmatch.Match) bool {
		return true
	})

	wantProjected := "DB_PASS=" + liveRef + "\nOLD_PASS=[REDACTED]\nPORT=5432\n"
	if projected != wantProjected {
		t.Fatalf("projected = %q, want %q", projected, wantProjected)
	}

	if len(replacements) != 2 {
		t.Fatalf("replacements = %+v, want 2", replacements)
	}
	if replacements[0].Reference != liveRef {
		t.Fatalf("replacement[0].Reference = %q, want %q", replacements[0].Reference, liveRef)
	}
	if replacements[1].Reference != "" {
		t.Fatalf("replacement[1].Reference = %q, want empty (placeholder)", replacements[1].Reference)
	}
}

func (*invariantCheckpointMgr) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}
