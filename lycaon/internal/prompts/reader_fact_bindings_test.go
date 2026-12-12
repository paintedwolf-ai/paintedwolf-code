package prompts

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/sandbox"
)

func testReaderVocab(t *testing.T) ReaderFactVocabulary {
	t.Helper()
	return ReaderFactVocabulary{
		Scalars: map[string]ReaderFactScalarSpec{
			"web_search_enabled": {Name: "web_search_enabled", Type: "bool"},
			"has_git":            {Name: "has_git", Type: "bool"},
			"session_mode":       {Name: "session_mode", Type: "string"},
		},
		Families: []ReaderFactFamilySpec{
			{Pattern: "profile_has_{tool}", Prefix: "profile_has_", Nested: false, Over: "tools", Type: "bool"},
		},
		Tools: map[string]bool{
			"read_file": true,
			"edit_file": true,
		},
	}
}

func completeTestReaderRegs() []ReaderBindingRegistration {
	src := ReaderFactSource{Symbol: "test.reader.source", Kind: ReaderSourceSession}
	all := ReaderApplicability{AllRoles: true}
	return []ReaderBindingRegistration{
		NewReaderScalarBinding(ReaderFactWebSearchEnabled, src, all, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactHasGit, src, all, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactSessionMode, src, all, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderFamilyBinding(ReaderFamilyProfileHas, ReaderFactSource{Symbol: "test.reader.family", Kind: ReaderSourceCatalog}, all, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
	}
}

func TestReaderBindingAssemblyRejections(t *testing.T) {
	t.Parallel()
	vocab := testReaderVocab(t)

	t.Run("closed_contract_accepts_complete_vocab", func(t *testing.T) {
		if _, err := AssembleReaderBindings(vocab, completeTestReaderRegs(), ReaderAssemblyOptions{RequireComplete: true}); err != nil {
			t.Fatalf("complete reader bindings failed: %v", err)
		}
	})

	t.Run("rejects_missing_scalar_in_closed_mode", func(t *testing.T) {
		regs := completeTestReaderRegs()[1:] // omits web_search_enabled
		_, err := AssembleReaderBindings(vocab, regs, ReaderAssemblyOptions{RequireComplete: true})
		if err == nil || !strings.Contains(err.Error(), "missing binding") || !strings.Contains(err.Error(), "web_search_enabled") {
			t.Fatalf("expected missing scalar error, got %v", err)
		}
	})

	t.Run("rejects_uncovered_role", func(t *testing.T) {
		regs := completeTestReaderRegs()
		regs[0].Applicability = ReaderApplicability{Roles: []string{ReaderRoleCoordinator}}
		_, err := AssembleReaderBindings(vocab, regs, ReaderAssemblyOptions{RequireComplete: true})
		if err == nil || !strings.Contains(err.Error(), "uncovered role") || !strings.Contains(err.Error(), ReaderRoleWorker) {
			t.Fatalf("expected uncovered worker role error, got %v", err)
		}
	})

	t.Run("rejects_duplicate_or_overlapping_roles", func(t *testing.T) {
		regs := completeTestReaderRegs()
		dup := regs[0]
		dup.Source.Symbol = "test.reader.duplicate"
		dup.Applicability = ReaderApplicability{Roles: []string{ReaderRoleWorker}}
		_, err := AssembleReaderBindings(vocab, append(regs, dup), ReaderAssemblyOptions{RequireComplete: false})
		if err == nil || !strings.Contains(err.Error(), "overlapping applicability") {
			t.Fatalf("expected overlapping applicability error, got %v", err)
		}
	})

	t.Run("rejects_extra_undeclared_scalar_and_family", func(t *testing.T) {
		extra := NewReaderScalarBinding(ReaderScalarKey[bool]{Name: "undeclared_flag", Type: "bool"},
			ReaderFactSource{Symbol: "test.extra", Kind: ReaderSourceSession},
			ReaderApplicability{AllRoles: true}, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession)
		_, err := AssembleReaderBindings(vocab, []ReaderBindingRegistration{extra}, ReaderAssemblyOptions{RequireComplete: false})
		if err == nil || !strings.Contains(err.Error(), "undeclared scalar") {
			t.Fatalf("expected undeclared scalar error, got %v", err)
		}

		extraFam := NewReaderFamilyBinding(ReaderFamilyKey[bool]{Pattern: "unknown_{x}", Prefix: "unknown_", Over: "tools", Type: "bool"},
			ReaderFactSource{Symbol: "test.extra.fam", Kind: ReaderSourceCatalog},
			ReaderApplicability{AllRoles: true}, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog)
		_, err = AssembleReaderBindings(vocab, []ReaderBindingRegistration{extraFam}, ReaderAssemblyOptions{RequireComplete: false})
		if err == nil || !strings.Contains(err.Error(), "undeclared family") {
			t.Fatalf("expected undeclared family error, got %v", err)
		}
	})

	t.Run("rejects_type_and_domain_mismatches", func(t *testing.T) {
		badType := NewReaderScalarBinding(ReaderScalarKey[string]{Name: "web_search_enabled", Type: "string"},
			ReaderFactSource{Symbol: "test.bad_type", Kind: ReaderSourceSession},
			ReaderApplicability{AllRoles: true}, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession)
		_, err := AssembleReaderBindings(vocab, []ReaderBindingRegistration{badType}, ReaderAssemblyOptions{RequireComplete: false})
		if err == nil || !strings.Contains(err.Error(), "type mismatch") {
			t.Fatalf("expected type mismatch error, got %v", err)
		}

		badDomain := NewReaderFamilyBinding(ReaderFamilyKey[bool]{Pattern: "profile_has_{tool}", Prefix: "profile_has_", Over: "skills", Type: "bool"},
			ReaderFactSource{Symbol: "test.bad_domain", Kind: ReaderSourceCatalog},
			ReaderApplicability{AllRoles: true}, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog)
		_, err = AssembleReaderBindings(vocab, []ReaderBindingRegistration{badDomain}, ReaderAssemblyOptions{RequireComplete: false})
		if err == nil || !strings.Contains(err.Error(), "domain mismatch") {
			t.Fatalf("expected domain mismatch error, got %v", err)
		}
	})

	t.Run("rejects_wrong_context_and_out_of_domain_family_member_at_runtime", func(t *testing.T) {
		workerOnly := NewReaderScalarBinding(ReaderFactHasGit,
			ReaderFactSource{Symbol: "test.worker_only", Kind: ReaderSourceSession},
			ReaderApplicability{Roles: []string{ReaderRoleWorker}}, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession)
		fam := NewReaderFamilyBinding(ReaderFamilyProfileHas,
			ReaderFactSource{Symbol: "test.fam", Kind: ReaderSourceCatalog},
			ReaderApplicability{AllRoles: true}, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog)
		set, err := AssembleReaderBindings(vocab, []ReaderBindingRegistration{workerOnly, fam}, ReaderAssemblyOptions{RequireComplete: false})
		if err != nil {
			t.Fatalf("assemble: %v", err)
		}
		coordPub, err := set.NewPublisher(ReaderRoleCoordinator)
		if err != nil {
			t.Fatalf("NewPublisher(coordinator): %v", err)
		}
		if err := PublishReaderScalar(coordPub, ReaderFactHasGit, true); err == nil || !strings.Contains(err.Error(), "not applicable") {
			t.Fatalf("expected wrong-role rejection, got %v", err)
		}
		if err := PublishReaderFamilyMember(coordPub, ReaderFamilyProfileHas, "nonexistent_tool", true); err == nil || !strings.Contains(err.Error(), "outside effective") {
			t.Fatalf("expected out-of-domain family member rejection, got %v", err)
		}
		if err := PublishReaderFamilyMember(coordPub, ReaderFamilyProfileHas, "read_file", true); err != nil {
			t.Fatalf("valid family member write failed: %v", err)
		}
		got, ok := ReaderFamilyProfileHas.ReadMember(coordPub.Project(), "read_file")
		if !ok || !got {
			t.Fatalf("ReadMember(read_file) = (%v, %v), want (true, true)", got, ok)
		}
	})
}

// TestLiveReaderObservationBindingsCatchSameTypeSwapsAndSessionLeakage exercises
// the real NewReader -> Facts -> Vars production entry point with independently varied
// sibling fields of identical types across interleaved sessions.
func TestLiveReaderObservationBindingsCatchSameTypeSwapsAndSessionLeakage(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		t.Fatalf("CatalogForConsumers: %v", err)
	}
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	if err != nil {
		t.Fatalf("LoadToolProfilesWithCatalog: %v", err)
	}
	schemas, _ := loadToolSchemaCached(eff)

	hostA := HostFacts{
		Profiles:              profiles,
		Schemas:               schemas,
		SessionMode:           "agent",
		RootCount:             2,
		HasGit:                true,
		HasAnyGitRoot:         true,
		OnWorkerBranch:        false,
		WebSearch:             false,
		ReviewsConfinedWrites: true,
		CommandExternalHidden: false,
		SessionScratchDir:     "/scratch/session-alpha",
	}
	hostB := HostFacts{
		Profiles:              profiles,
		Schemas:               schemas,
		SessionMode:           "ask",
		RootCount:             1,
		HasGit:                false,
		HasAnyGitRoot:         true,
		OnWorkerBranch:        true,
		WebSearch:             true,
		ReviewsConfinedWrites: false,
		CommandExternalHidden: true,
		SessionScratchDir:     "/scratch/session-beta",
	}

	readerA, err := NewReader(hostA, TurnProjection{ProfileID: CoordinatorProfileID, Declared: true})
	if err != nil {
		t.Fatalf("NewReader(A): %v", err)
	}
	readerB, err := NewReader(hostB, TurnProjection{ProfileID: CoordinatorProfileID, Declared: true})
	if err != nil {
		t.Fatalf("NewReader(B): %v", err)
	}

	varsA, err := Vars(readerA, nil)
	if err != nil {
		t.Fatalf("Vars(A): %v", err)
	}
	varsB, err := Vars(readerB, nil)
	if err != nil {
		t.Fatalf("Vars(B): %v", err)
	}

	// Independent assertions on session A (catching any bool or string field swap).
	assertReaderScalar(t, varsA, ReaderFactWebSearchEnabled, false)
	assertReaderScalar(t, varsA, ReaderFactHasGit, true)
	assertReaderScalar(t, varsA, ReaderFactHasAnyGitRoot, true)
	assertReaderScalar(t, varsA, ReaderFactOnWorkerBranch, false)
	assertReaderScalar(t, varsA, ReaderFactReviewsConfinedWrites, true)
	assertReaderScalar(t, varsA, ReaderFactCommandExternalHidden, false)
	assertReaderScalar(t, varsA, ReaderFactCommandExternalShown, true)
	assertReaderScalar(t, varsA, ReaderFactSessionMode, "agent")
	assertReaderScalar(t, varsA, ReaderFactSessionScratchDir, "/scratch/session-alpha")
	assertReaderScalar(t, varsA, ReaderFactRootCount, 2)
	assertReaderScalar(t, varsA, ReaderFactMultiRoot, true)

	// Independent assertions on session B (proving no cross-session leakage and catching swaps).
	assertReaderScalar(t, varsB, ReaderFactWebSearchEnabled, true)
	assertReaderScalar(t, varsB, ReaderFactHasGit, false)
	assertReaderScalar(t, varsB, ReaderFactHasAnyGitRoot, true)
	assertReaderScalar(t, varsB, ReaderFactOnWorkerBranch, true)
	assertReaderScalar(t, varsB, ReaderFactReviewsConfinedWrites, false)
	assertReaderScalar(t, varsB, ReaderFactCommandExternalHidden, true)
	assertReaderScalar(t, varsB, ReaderFactCommandExternalShown, false)
	assertReaderScalar(t, varsB, ReaderFactSessionMode, "ask")
	assertReaderScalar(t, varsB, ReaderFactSessionScratchDir, "/scratch/session-beta")
	assertReaderScalar(t, varsB, ReaderFactRootCount, 1)
	assertReaderScalar(t, varsB, ReaderFactMultiRoot, false)

	// Verify profile_has family reacts to WebSearch gating through the typed family accessor.
	if hasWebA, ok := ReaderFamilyProfileHas.ReadMember(varsA, "web_search"); !ok || hasWebA {
		t.Fatalf("session A profile_has_web_search = (%v, %v), want (false, true)", hasWebA, ok)
	}
	if _, err := Vars(readerA, map[string]any{"web_search_enabled": true}); err == nil {
		t.Fatal("Vars must reject occurrence key shadowing declared reader fact web_search_enabled")
	}
}

func assertReaderScalar[T comparable](t *testing.T, vars map[string]any, key ReaderScalarKey[T], want T) {
	t.Helper()
	got, ok := key.Read(vars)
	if !ok {
		t.Fatalf("scalar %s missing or wrong type in vars", key.Name)
	}
	if got != want {
		t.Fatalf("scalar %s = %v, want %v", key.Name, got, want)
	}
}
