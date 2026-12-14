package hitl

import (
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestNativeApprovalCapacityCoversAnsweringBeforePublication(t *testing.T) {
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "read production capacity", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "create production memory", err)
	option := CurrentActionOption()
	option.Coverage = strings.Repeat("x", 200<<16)
	projection, release, err := NewNativeAuthorityProjection(t.Context(), memory, []ApprovalOption{option})
	testutil.FailErr(t, "encode a plan that fits creation", err)
	release()
	var capacity *toolcontract.ProgramMemoryLimitError
	if err := admitAuthorityLifecycle(t.Context(), projection, []ApprovalOption{option}); !errors.As(err, &capacity) {
		t.Fatalf("unanswerable plan passed publication admission: %v", err)
	}
	if memory.InUse().State != 0 {
		t.Fatal("publication retained encoder state")
	}
}

func TestNativeAuthorityFailureReleasesEachAdmittedPhase(t *testing.T) {
	original := CurrentActionOption()
	source, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 64 << 20})
	testutil.FailErr(t, "create encoding ledger", err)
	projection, release, err := NewNativeAuthorityProjection(t.Context(), source, []ApprovalOption{original})
	testutil.FailErr(t, "encode authority fixture", err)
	release()
	for _, maximum := range []int64{128, 4096, 16384, 65536} {
		state, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: maximum, State: maximum})
		testutil.FailErr(t, "create bounded phase ledger", err)
		_, retained, err := RestoreNativeAuthorityProjection(t.Context(), state, projection.Representation(), projection.Digest(), projection.Canonical())
		if err == nil {
			retained()
		}
		if state.InUse().State != 0 {
			t.Fatalf("restore at %d retained %d bytes", maximum, state.InUse().State)
		}
	}
}

func TestNativeAuthorityCheckedPathIdentitiesRoundTripAndStrictBounds(t *testing.T) {
	type namedKey string
	if !authorityKnownType(reflect.TypeFor[map[string]string]()) {
		t.Fatal("map[string]string must be declared in authorityKnownType")
	}
	if authorityKnownType(reflect.TypeFor[map[namedKey]string]()) {
		t.Fatal("named string-key map must not be admitted by authorityKnownType")
	}
	if authorityKnownType(reflect.TypeFor[map[string]int]()) {
		t.Fatal("map[string]int must not be admitted by authorityKnownType")
	}

	rawA := "/fixture/dir-\xff/leaf"
	rawB := "/fixture/dir-\xfe/leaf"
	utf8Path := "/fixture/plain/leaf"
	wantIDs := map[string]string{
		utf8Path: "dev:1:ino:100",
		rawA:     "dev:1:ino:200",
		rawB:     "dev:1:ino:300",
	}

	option := ApprovalOption{
		ID: "path_access_chat", Kind: ApprovalOptionLease, Rung: ApprovalRungChat, Scope: ApprovalGrantScopeChat,
		Title: TitleAllowForThisChat, Coverage: "write access", ExpiresWhen: ExpiresWhenChatDeleted, ReaskWhen: "r",
		DecisionAction: ApprovalOptionApprove,
		Authority: []ApprovalAuthorityDelta{{
			Kind: AuthorityGrant,
			Grant: &ApprovalGrant{
				ID:            "grant_checked_ids",
				Scope:         ApprovalGrantScopeChat,
				ChatSessionID: "chat-1",
				ProjectID:     "proj-1",
				Coverage:      "write access",
				Predicate: ApprovalGrantPredicate{
					Category: ApprovalGrantCategoryPath,
					Pattern:  utf8Path,
					Path:     &pathgrant.Path{Path: utf8Path, Access: pathgrant.AccessWrite, Tree: true},
				},
			},
			CheckedPathIdentities:      maps.Clone(wantIDs),
			RequireCheckedPathIdentity: true,
		}},
	}

	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 64 << 20})
	testutil.FailErr(t, "create memory", err)
	projection, releaseProj, err := NewNativeAuthorityProjection(t.Context(), memory, []ApprovalOption{option})
	testutil.FailErr(t, "encode option with populated CheckedPathIdentities", err)
	defer func() {
		releaseProj()
		if memory.InUse().State != 0 {
			t.Fatalf("projection retained %d bytes after release", memory.InUse().State)
		}
	}()

	restored, releaseRestored, err := RestoreNativeAuthorityProjection(t.Context(), memory, projection.Representation(), projection.Digest(), projection.Canonical())
	testutil.FailErr(t, "restore projection", err)
	defer releaseRestored()

	decoded, releaseDecoded, err := restored.Options(t.Context(), memory)
	testutil.FailErr(t, "decode restored options", err)
	defer releaseDecoded()

	if len(decoded) != 1 || len(decoded[0].Authority) != 1 {
		t.Fatalf("decoded options = %+v, want 1 option with 1 delta", decoded)
	}
	gotDelta := decoded[0].Authority[0]
	if !gotDelta.RequireCheckedPathIdentity {
		t.Fatal("RequireCheckedPathIdentity was lost on native replay")
	}
	if !maps.Equal(gotDelta.CheckedPathIdentities, wantIDs) {
		t.Fatalf("CheckedPathIdentities = %#v, want %#v", gotDelta.CheckedPathIdentities, wantIDs)
	}

	// Malformed map value, non-map type, and unknown fields must fail closed and release reservations.
	tree, releaseTree, err := restored.value.Value(t.Context(), memory)
	testutil.FailErr(t, "decode raw tree", err)
	defer releaseTree()

	for _, tc := range []struct {
		name   string
		mutate func(delta map[string]any)
	}{
		{"non-string map value", func(d map[string]any) { d["checked_path_identities"] = map[string]any{utf8Path: true} }},
		{"non-map value", func(d map[string]any) { d["checked_path_identities"] = "not-a-map" }},
		{"unknown struct field", func(d map[string]any) { d["unexpected_field"] = "x" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bounded, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 64 << 20})
			testutil.FailErr(t, "create bounded memory", err)
			// Shallow-clone top-level option and delta maps for isolated mutation.
			optMap := maps.Clone(tree.([]any)[0].(map[string]any))
			deltaMap := maps.Clone(optMap["authority"].([]any)[0].(map[string]any))
			tc.mutate(deltaMap)
			optMap["authority"] = []any{deltaMap}
			if _, _, err := bindNativeAuthority(t.Context(), bounded, []any{optMap}); err == nil {
				t.Fatalf("%s unexpectedly succeeded", tc.name)
			}
			if bounded.InUse().State != 0 {
				t.Fatalf("%s leaked %d state bytes on failure", tc.name, bounded.InUse().State)
			}
		})
	}

	// Tight capacity cap during restore/decode must fail closed and release all reservations.
	for _, capBytes := range []int64{128, 512, 2048} {
		tight, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: capBytes, State: capBytes})
		testutil.FailErr(t, "create tight memory", err)
		if _, rel, err := RestoreNativeAuthorityProjection(t.Context(), tight, projection.Representation(), projection.Digest(), projection.Canonical()); err == nil {
			rel()
		}
		if tight.InUse().State != 0 {
			t.Fatalf("tight restore at %d retained %d bytes", capBytes, tight.InUse().State)
		}
	}
}
