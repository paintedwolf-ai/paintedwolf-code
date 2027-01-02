package prompts

import (
	"maps"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/readerfactspec"
	"github.com/lycaon/lycaon/internal/sandbox"
)

func testReaderVocab(t *testing.T) ReaderFactVocabulary {
	t.Helper()
	return ReaderFactVocabulary{
		Scalars: map[string]readerfactspec.Scalar{
			"web_search_enabled": {Name: "web_search_enabled", Type: "bool"},
			"has_git":            {Name: "has_git", Type: "bool"},
			"session_mode":       {Name: "session_mode", Type: "string"},
		},
		Families: []readerfactspec.Family{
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

func TestReaderBindingAssemblyRejectionsAndImpersonation(t *testing.T) {
	t.Parallel()
	vocab := testReaderVocab(t)

	t.Run("closed_contract_accepts_complete_vocab", func(t *testing.T) {
		t.Parallel()
		if _, err := AssembleReaderBindings(vocab, completeTestReaderRegs(), ReaderAssemblyOptions{RequireComplete: true}); err != nil {
			t.Fatalf("complete reader bindings failed: %v", err)
		}
	})

	t.Run("rejects_missing_scalar_in_closed_mode", func(t *testing.T) {
		t.Parallel()
		regs := completeTestReaderRegs()[1:] // omits web_search_enabled
		set, err := AssembleReaderBindings(vocab, regs, ReaderAssemblyOptions{RequireComplete: true})
		if err == nil || set != nil {
			t.Fatalf("expected missing scalar rejection, got set=%v err=%v", set != nil, err)
		}
	})

	t.Run("rejects_uncovered_role", func(t *testing.T) {
		t.Parallel()
		regs := completeTestReaderRegs()
		regs[0].Applicability = ReaderApplicability{Roles: []string{ReaderRoleCoordinator}}
		set, err := AssembleReaderBindings(vocab, regs, ReaderAssemblyOptions{RequireComplete: true})
		if err == nil || set != nil {
			t.Fatalf("expected uncovered worker role rejection, got set=%v err=%v", set != nil, err)
		}
	})

	t.Run("rejects_duplicate_or_overlapping_roles", func(t *testing.T) {
		t.Parallel()
		regs := completeTestReaderRegs()
		dup := regs[0]
		dup.Source.Symbol = "test.reader.duplicate"
		dup.Applicability = ReaderApplicability{Roles: []string{ReaderRoleWorker}}
		set, err := AssembleReaderBindings(vocab, append(regs, dup), ReaderAssemblyOptions{RequireComplete: false})
		if err == nil || set != nil {
			t.Fatalf("expected overlapping applicability rejection, got set=%v err=%v", set != nil, err)
		}
	})

	t.Run("rejects_extra_undeclared_scalar_and_family", func(t *testing.T) {
		t.Parallel()
		extra := NewReaderScalarBinding(ReaderScalarKey[bool]{Name: "undeclared_flag", Type: "bool"},
			ReaderFactSource{Symbol: "test.extra", Kind: ReaderSourceSession},
			ReaderApplicability{AllRoles: true}, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession)
		set, err := AssembleReaderBindings(vocab, []ReaderBindingRegistration{extra}, ReaderAssemblyOptions{RequireComplete: false})
		if err == nil || set != nil {
			t.Fatalf("expected undeclared scalar rejection, got set=%v err=%v", set != nil, err)
		}

		extraFam := NewReaderFamilyBinding(ReaderFamilyKey[bool]{Pattern: "unknown_{x}", Prefix: "unknown_", Over: "tools", Type: "bool"},
			ReaderFactSource{Symbol: "test.extra.fam", Kind: ReaderSourceCatalog},
			ReaderApplicability{AllRoles: true}, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog)
		set, err = AssembleReaderBindings(vocab, []ReaderBindingRegistration{extraFam}, ReaderAssemblyOptions{RequireComplete: false})
		if err == nil || set != nil {
			t.Fatalf("expected undeclared family rejection, got set=%v err=%v", set != nil, err)
		}
	})

	t.Run("rejects_type_and_domain_mismatches", func(t *testing.T) {
		t.Parallel()
		badType := NewReaderScalarBinding(ReaderScalarKey[string]{Name: "web_search_enabled", Type: "string"},
			ReaderFactSource{Symbol: "test.bad_type", Kind: ReaderSourceSession},
			ReaderApplicability{AllRoles: true}, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession)
		set, err := AssembleReaderBindings(vocab, []ReaderBindingRegistration{badType}, ReaderAssemblyOptions{RequireComplete: false})
		if err == nil || set != nil {
			t.Fatalf("expected type mismatch rejection, got set=%v err=%v", set != nil, err)
		}

		badDomain := NewReaderFamilyBinding(ReaderFamilyKey[bool]{Pattern: "profile_has_{tool}", Prefix: "profile_has_", Over: "skills", Type: "bool"},
			ReaderFactSource{Symbol: "test.bad_domain", Kind: ReaderSourceCatalog},
			ReaderApplicability{AllRoles: true}, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog)
		set, err = AssembleReaderBindings(vocab, []ReaderBindingRegistration{badDomain}, ReaderAssemblyOptions{RequireComplete: false})
		if err == nil || set != nil {
			t.Fatalf("expected domain mismatch rejection, got set=%v err=%v", set != nil, err)
		}
	})

	t.Run("rejects_wrong_context_impersonation_and_out_of_domain_family_member", func(t *testing.T) {
		t.Parallel()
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
		if src, err := coordPub.ForSource("test.unregistered"); err == nil || src != nil {
			t.Fatalf("expected unregistered source rejection, got src=%v err=%v", src != nil, err)
		}
		workerSrc, err := coordPub.ForSource("test.worker_only")
		if err != nil {
			t.Fatalf("ForSource(test.worker_only): %v", err)
		}
		famSrc, err := coordPub.ForSource("test.fam")
		if err != nil {
			t.Fatalf("ForSource(test.fam): %v", err)
		}
		// Wrong-role rejection.
		if err := PublishReaderScalar(workerSrc, ReaderFactHasGit, true); err == nil {
			t.Fatal("expected wrong-role rejection, got nil")
		}
		// Source impersonation rejection: workerSrc cannot publish profile_has (bound to test.fam).
		if err := PublishReaderFamilyMember(workerSrc, ReaderFamilyProfileHas, "read_file", true); err == nil {
			t.Fatal("expected source impersonation rejection on family, got nil")
		}
		// Out-of-domain family member rejection.
		if err := PublishReaderFamilyMember(famSrc, ReaderFamilyProfileHas, "nonexistent_tool", true); err == nil {
			t.Fatal("expected out-of-domain family member rejection, got nil")
		}
		rejectedProjected := map[string]any{}
		coordPub.ApplyTo(rejectedProjected)
		if _, ok := rejectedProjected[ReaderFactHasGit.Name]; ok {
			t.Fatalf("rejected wrong-role write must not publish %s", ReaderFactHasGit.Name)
		}
		if _, ok := readReaderFamilyMember(rejectedProjected, ReaderFamilyProfileHas, "read_file"); ok {
			t.Fatal("impersonated family write must not publish read_file")
		}
		if _, ok := readReaderFamilyMember(rejectedProjected, ReaderFamilyProfileHas, "nonexistent_tool"); ok {
			t.Fatal("out-of-domain family write must not publish nonexistent_tool")
		}
		if err := PublishReaderFamilyMember(famSrc, ReaderFamilyProfileHas, "read_file", true); err != nil {
			t.Fatalf("valid family member write failed: %v", err)
		}
		projected := map[string]any{}
		coordPub.ApplyTo(projected)
		got, ok := readReaderFamilyMember(projected, ReaderFamilyProfileHas, "read_file")
		if !ok || !got {
			t.Fatalf("readReaderFamilyMember(read_file) = (%v, %v), want (true, true)", got, ok)
		}
	})
}

func TestHostReaderBindingsOmissionFailuresAndReloadSnapshotPreservation(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		t.Fatalf("CatalogForConsumers: %v", err)
	}
	vocab, err := BuildReaderFactVocabulary(eff)
	if err != nil {
		t.Fatalf("BuildReaderFactVocabulary: %v", err)
	}

	// Prove removing an actual registration from EACH migrated Reader domain fails closed-contract assembly.
	fullRegs := wiredHostReaderRegistrations()
	omissions := []struct {
		domain string
		name   string
	}{
		{"session_scalar", "web_search_enabled"},
		{"vision_scalar", "caps.vision"},
		{"derived_scalar", "multi_root"},
		{"coordinator_worker_scalar", "write_globs"},
		{"visual_show_scalar", "visual_show_available"},
		{"profile_has_family", "profile_has_{tool}"},
		{"profile_can_request_family", "profile_can_request.{tool}"},
		{"mints_family", "mints.{kind}"},
		{"receipt_kind_family", "receipt_kind.{tool}"},
		{"agent_has_skill_family", "agent_has_skill_{skill}"},
		{"can_run_family", "can_run.{program}"},
	}
	for _, tc := range omissions {
		t.Run("omitted_"+tc.domain, func(t *testing.T) {
			pruned := make([]ReaderBindingRegistration, 0, len(fullRegs))
			removed := 0
			for _, r := range fullRegs {
				if r.Name == tc.name {
					removed++
					continue
				}
				pruned = append(pruned, r)
			}
			if removed == 0 {
				t.Fatalf("expected to prune at least one registration for %s", tc.name)
			}
			set, err := assembleHostReaderBindings(vocab, pruned)
			if err == nil || set != nil {
				t.Fatalf("omitting %s (%s) must fail assembly with nil set, got set=%v err=%v", tc.domain, tc.name, set != nil, err)
			}
		})
	}

	// Verify per-catalog caching and in-flight snapshot preservation across catalog reload/customization.
	bindingsV1a, err := HostReaderBindings(eff)
	if err != nil {
		t.Fatalf("HostReaderBindings(v1): %v", err)
	}
	bindingsV1b, err := HostReaderBindings(eff)
	if err != nil {
		t.Fatalf("HostReaderBindings(v1 second call): %v", err)
	}
	if bindingsV1a != bindingsV1b {
		t.Fatal("HostReaderBindings should resolve once per effective catalog revision")
	}

	// Start an in-flight publisher captured on v1.
	pubV1, err := bindingsV1a.NewPublisher(ReaderRoleCoordinator)
	if err != nil {
		t.Fatalf("NewPublisher(v1): %v", err)
	}
	famPubV1, err := pubV1.ForSource(readerSourceProfileHas)
	if err != nil {
		t.Fatalf("ForSource(v1): %v", err)
	}

	// Reload into a customized catalog revision v2 that adds a custom tool schema.
	customized := *eff
	customized.Revision = eff.Revision + "-custom-tool-v2"
	customized.Loaded = maps.Clone(eff.Loaded)
	customized.Loaded["tools/schemas/custom_probe"] = extpacks.UnitEffective{
		WinnerPackID: "custom/ext",
		Content:      []byte("{}"),
	}
	bindingsV2, err := HostReaderBindings(&customized)
	if err != nil {
		t.Fatalf("HostReaderBindings(v2): %v", err)
	}
	if bindingsV2 == bindingsV1a {
		t.Fatal("catalog reload must produce a distinct validated ReaderBindingSet")
	}

	// In-flight v1 publisher must retain its captured v1 domain and reject custom_probe.
	if err := PublishReaderFamilyMember(famPubV1, ReaderFamilyProfileHas, "custom_probe", true); err == nil {
		t.Fatal("in-flight v1 publisher must reject v2 custom tool, got nil")
	}
	v1Projected := map[string]any{}
	pubV1.ApplyTo(v1Projected)
	if _, ok := readReaderFamilyMember(v1Projected, ReaderFamilyProfileHas, "custom_probe"); ok {
		t.Fatal("rejected custom_probe must not be published on v1 publisher")
	}
	// New v2 publisher must admit custom_probe and still reject undeclared tools.
	pubV2, err := bindingsV2.NewPublisher(ReaderRoleCoordinator)
	if err != nil {
		t.Fatalf("NewPublisher(v2): %v", err)
	}
	famPubV2, err := pubV2.ForSource(readerSourceProfileHas)
	if err != nil {
		t.Fatalf("ForSource(v2): %v", err)
	}
	if err := PublishReaderFamilyMember(famPubV2, ReaderFamilyProfileHas, "custom_probe", true); err != nil {
		t.Fatalf("reloaded v2 publisher must admit custom_probe: %v", err)
	}
	if err := PublishReaderFamilyMember(famPubV2, ReaderFamilyProfileHas, "still_undeclared", true); err == nil {
		t.Fatal("reloaded v2 publisher must reject undeclared tool, got nil")
	}
	v2Projected := map[string]any{}
	pubV2.ApplyTo(v2Projected)
	if _, ok := readReaderFamilyMember(v2Projected, ReaderFamilyProfileHas, "still_undeclared"); ok {
		t.Fatal("rejected still_undeclared must not be published on v2 publisher")
	}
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
		WorkerLeg:             true,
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
	assertReaderScalar(t, varsA, ReaderFactWorkerLeg, false)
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
	assertReaderScalar(t, varsB, ReaderFactWorkerLeg, true)
	assertReaderScalar(t, varsB, ReaderFactReviewsConfinedWrites, false)
	assertReaderScalar(t, varsB, ReaderFactCommandExternalHidden, true)
	assertReaderScalar(t, varsB, ReaderFactCommandExternalShown, false)
	assertReaderScalar(t, varsB, ReaderFactSessionMode, "ask")
	assertReaderScalar(t, varsB, ReaderFactSessionScratchDir, "/scratch/session-beta")
	assertReaderScalar(t, varsB, ReaderFactRootCount, 1)
	assertReaderScalar(t, varsB, ReaderFactMultiRoot, false)

	// Verify profile_has family reacts to WebSearch gating through the typed family accessor.
	if hasWebA, ok := readReaderFamilyMember(varsA, ReaderFamilyProfileHas, "web_search"); !ok || hasWebA {
		t.Fatalf("session A profile_has_web_search = (%v, %v), want (false, true)", hasWebA, ok)
	}
	assertVarsRejectShadowing(t, readerA)
}

func assertVarsRejectShadowing(t *testing.T, readerA Reader) {
	t.Helper()
	if _, err := Vars(readerA, map[string]any{"web_search_enabled": true}); err == nil {
		t.Fatal("Vars must reject occurrence key shadowing declared reader fact web_search_enabled")
	}
	if _, err := Vars(readerA, map[string]any{"profile_can_request": map[string]bool{}}); err == nil {
		t.Fatal("Vars must reject occurrence key shadowing reserved reader family profile_can_request")
	}
}

func TestHostReaderBindingsCompleteCoverageAndRoleIsolation(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		t.Fatalf("CatalogForConsumers: %v", err)
	}
	bindings, err := HostReaderBindings(eff)
	if err != nil {
		t.Fatalf("HostReaderBindings: %v", err)
	}
	vocab := bindings.Vocabulary()
	for name := range vocab.Scalars {
		if len(bindings.ScalarBindings(name)) == 0 {
			t.Fatalf("declared scalar %q has no registered binding", name)
		}
	}
	for _, fam := range vocab.Families {
		if len(bindings.FamilyBindings(fam.Pattern)) == 0 {
			t.Fatalf("declared family %q has no registered binding", fam.Pattern)
		}
	}

	// Coordinator publisher cannot impersonate worker source for role-disjoint facts.
	coordPub, err := bindings.NewPublisher(ReaderRoleCoordinator)
	if err != nil {
		t.Fatalf("NewPublisher(coordinator): %v", err)
	}
	workerSrc, err := coordPub.ForSource(readerSourceWorkerFacts)
	if err != nil {
		t.Fatalf("ForSource(worker): %v", err)
	}
	if err := PublishReaderScalar(workerSrc, ReaderFactWriteGlobs, []string{"**"}); err == nil {
		t.Fatalf("coordinator role must reject worker source publishing write_globs, got %v", err)
	}
	if value, present := coordPub.Project()[ReaderFactWriteGlobs.Name]; present {
		t.Fatalf("rejected publication leaked %q: %v", ReaderFactWriteGlobs.Name, value)
	}

	// Worker publisher cannot impersonate coordinator source for role-disjoint facts.
	workerPub, err := bindings.NewPublisher(ReaderRoleWorker)
	if err != nil {
		t.Fatalf("NewPublisher(worker): %v", err)
	}
	coordSrc, err := workerPub.ForSource(readerSourceCoordinatorFacts)
	if err != nil {
		t.Fatalf("ForSource(coordinator): %v", err)
	}
	if err := PublishReaderScalar(coordSrc, ReaderFactSurfaceCardLabel, "spoof"); err == nil {
		t.Fatalf("worker role must reject coordinator source publishing surface_card_label, got %v", err)
	}
	if value, present := workerPub.Project()[ReaderFactSurfaceCardLabel.Name]; present {
		t.Fatalf("rejected publication leaked %q: %v", ReaderFactSurfaceCardLabel.Name, value)
	}
}

func TestReaderWithVisionAndReloadSkillSnapshotIsolation(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		t.Fatalf("CatalogForConsumers: %v", err)
	}
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	if err != nil {
		t.Fatalf("LoadToolProfilesWithCatalog: %v", err)
	}
	schemas, _ := loadToolSchemaCached(eff)

	baseReader, err := NewReader(HostFacts{
		Catalog:     eff,
		Profiles:    profiles,
		Schemas:     schemas,
		RootCount:   1,
		HasGit:      true,
		WebSearch:   true,
		SessionMode: "agent",
	}, TurnProjection{ProfileID: CoordinatorProfileID, Declared: true})
	if err != nil {
		t.Fatalf("NewReader(base): %v", err)
	}
	visionReader := baseReader.WithVision(true)
	baseVars, err := Vars(baseReader, nil)
	if err != nil {
		t.Fatalf("Vars(base): %v", err)
	}
	visionVars, err := Vars(visionReader, nil)
	if err != nil {
		t.Fatalf("Vars(vision): %v", err)
	}
	assertReaderScalar(t, baseVars, ReaderFactCapsVision, false)
	assertReaderScalar(t, visionVars, ReaderFactCapsVision, true)

	// Reload into a customized catalog revision v2 that adds a stock skill.
	customSkill := "synthetic-reload-skill"
	customSkillNorm := "synthetic_reload_skill"
	v2 := *eff
	v2.Revision = eff.Revision + "-skill-reload-v2"
	v2.Loaded = maps.Clone(eff.Loaded)
	v2.Loaded["skills/"+customSkill] = extpacks.UnitEffective{
		ID:           "skills/" + customSkill,
		Kind:         "skills",
		WinnerPackID: "painted-wolf/platform",
		Content:      []byte("---\nname: " + customSkill + "\ndescription: synthetic\n---\nbody"),
	}
	v2Reader, err := NewReader(HostFacts{
		Catalog:     &v2,
		Profiles:    profiles,
		Schemas:     schemas,
		RootCount:   1,
		HasGit:      true,
		WebSearch:   true,
		SessionMode: "agent",
	}, TurnProjection{ProfileID: CoordinatorProfileID, Declared: true})
	if err != nil {
		t.Fatalf("NewReader(v2): %v", err)
	}
	skillOcc := map[string]any{
		"agent_skills": []AgentSkillView{{Name: customSkill, Description: "synthetic"}},
	}
	v1VarsAfterReload, err := Vars(baseReader, skillOcc)
	if err != nil {
		t.Fatalf("Vars(v1 after reload): %v", err)
	}
	v2Vars, err := Vars(v2Reader, skillOcc)
	if err != nil {
		t.Fatalf("Vars(v2): %v", err)
	}
	if _, exists := ReaderFamilyAgentHasSkill.ReadMember(v1VarsAfterReload, customSkillNorm); exists {
		t.Fatal("in-flight v1 reader must not acquire v2 stock skill membership after reload")
	}
	if active, ok := ReaderFamilyAgentHasSkill.ReadMember(v2Vars, customSkillNorm); !ok || !active {
		t.Fatalf("v2 reader agent_has_skill_%s = (%v, %v), want (true, true)", customSkillNorm, active, ok)
	}
}

func TestReaderCatalogIsolationAcrossRevisionsAndAgentErrors(t *testing.T) {
	effA, err := extpacks.CatalogForConsumers()
	if err != nil {
		t.Fatalf("CatalogForConsumers: %v", err)
	}
	implUnit, ok := effA.Loaded["agents/implementer"]
	if !ok {
		t.Fatal("stock catalog missing agents/implementer")
	}
	implRaw := string(implUnit.Content)
	if !strings.Contains(implRaw, "tool_profile: implement") {
		t.Fatalf("unexpected agents/implementer content: missing tool_profile: implement")
	}

	// Revision B keeps the same agent ID ("implementer") but changes its tool profile to explore_readonly.
	effB := *effA
	effB.Revision = effA.Revision + "-implementer-readonly-revB"
	effB.Loaded = maps.Clone(effA.Loaded)
	implUnitB := implUnit
	implUnitB.Content = []byte(strings.Replace(implRaw, "tool_profile: implement", "tool_profile: explore_readonly", 1))
	effB.Loaded["agents/implementer"] = implUnitB

	profiles, err := sandbox.LoadToolProfilesWithCatalog(effA)
	if err != nil {
		t.Fatalf("LoadToolProfilesWithCatalog: %v", err)
	}
	schemas, _ := loadToolSchemaCached(effA)

	buildCoordVars := func(cat *extpacks.EffectiveCatalog, mode string) map[string]any {
		t.Helper()
		r, rErr := NewReader(HostFacts{
			Catalog:        cat,
			Profiles:       profiles,
			Schemas:        schemas,
			SessionMode:    mode,
			RootCount:      1,
			HasGit:         true,
			WebSearch:      true,
			SpawnAllowlist: []string{"implementer"},
		}, TurnProjection{ProfileID: CoordinatorProfileID, Declared: true})
		if rErr != nil {
			t.Fatalf("NewReader(%s, %s): %v", cat.Revision, mode, rErr)
		}
		v, vErr := Vars(r, nil)
		if vErr != nil {
			t.Fatalf("Vars(%s, %s): %v", cat.Revision, mode, vErr)
		}
		return v
	}

	// Interleave A -> B -> A in agent and ask modes: A stays stable while B reflects explore_readonly.
	varsAgentA1 := buildCoordVars(effA, "agent")
	varsAgentB := buildCoordVars(&effB, "agent")
	varsAgentA2 := buildCoordVars(effA, "agent")
	assertReaderScalar(t, varsAgentA1, ReaderFactCanSpawnImplementer, true)
	assertReaderScalar(t, varsAgentA1, ReaderFactCanSpawnWorkers, true)
	assertReaderScalar(t, varsAgentB, ReaderFactCanSpawnImplementer, false)
	assertReaderScalar(t, varsAgentB, ReaderFactCanSpawnWorkers, true)
	assertReaderScalar(t, varsAgentA2, ReaderFactCanSpawnImplementer, true)

	varsAskA := buildCoordVars(effA, "ask")
	varsAskB := buildCoordVars(&effB, "ask")
	assertReaderScalar(t, varsAskA, ReaderFactCanSpawnImplementer, false)
	assertReaderScalar(t, varsAskA, ReaderFactCanSpawnWorkers, false)
	assertReaderScalar(t, varsAskB, ReaderFactCanSpawnImplementer, false)
	assertReaderScalar(t, varsAskB, ReaderFactCanSpawnWorkers, true)

	// Scope resolution in DeclaredReader must use the supplied catalog, not global ToolProfileForAgent.
	declA, err := DeclaredReader(effA, "implementer")
	if err != nil {
		t.Fatalf("DeclaredReader(A, implementer): %v", err)
	}
	declB, err := DeclaredReader(&effB, "implementer")
	if err != nil {
		t.Fatalf("DeclaredReader(B, implementer): %v", err)
	}
	if declA.ProfileID() != "implement" {
		t.Fatalf("DeclaredReader(A, implementer).ProfileID() = %q, want implement", declA.ProfileID())
	}
	if declB.ProfileID() != "explore_readonly" {
		t.Fatalf("DeclaredReader(B, implementer).ProfileID() = %q, want explore_readonly", declB.ProfileID())
	}
}

func TestReaderCatalogErrorsDoNotBorrowGlobalState(t *testing.T) {
	effA, err := extpacks.CatalogForConsumers()
	if err != nil {
		t.Fatalf("CatalogForConsumers: %v", err)
	}
	implUnit, ok := effA.Loaded["agents/implementer"]
	if !ok {
		t.Fatal("stock catalog missing agents/implementer")
	}
	profiles, err := sandbox.LoadToolProfilesWithCatalog(effA)
	if err != nil {
		t.Fatalf("LoadToolProfilesWithCatalog: %v", err)
	}
	schemas, _ := loadToolSchemaCached(effA)

	// Broken catalog must propagate agent definition load errors rather than borrowing global state.
	effBroken := *effA
	effBroken.Revision = effA.Revision + "-broken-agentdef"
	effBroken.Loaded = maps.Clone(effA.Loaded)
	brokenUnit := implUnit
	brokenUnit.Content = []byte(":::not-valid-yaml:::\n\t[")
	effBroken.Loaded["agents/implementer"] = brokenUnit

	if _, err := NewReader(HostFacts{
		Catalog:        &effBroken,
		Profiles:       profiles,
		Schemas:        schemas,
		SessionMode:    "agent",
		RootCount:      1,
		HasGit:         true,
		WebSearch:      true,
		SpawnAllowlist: []string{"implementer"},
	}, TurnProjection{ProfileID: CoordinatorProfileID, Declared: true}); err == nil {
		t.Fatal("NewReader with broken agent definition catalog must return error instead of falling back to global state")
	}
	if _, err := DeclaredReader(&effBroken, "implementer"); err == nil {
		t.Fatal("DeclaredReader with broken agent definition catalog must return error instead of falling back to global state")
	}

	// Otherwise-valid catalog whose worker names a missing tool profile must propagate
	// the concrete surface resolution error rather than silently counting the worker.
	effMissingProfile := *effA
	effMissingProfile.Revision = effA.Revision + "-missing-worker-profile"
	effMissingProfile.Loaded = maps.Clone(effA.Loaded)
	missingUnit := implUnit
	missingUnit.Content = []byte(strings.Replace(
		string(implUnit.Content),
		"tool_profile: implement",
		"tool_profile: nonexistent_profile_xyz\ncapabilities:\n  - external",
		1,
	))
	effMissingProfile.Loaded["agents/implementer"] = missingUnit

	if _, err := NewReader(HostFacts{
		Catalog:        &effMissingProfile,
		Profiles:       profiles,
		Schemas:        schemas,
		SessionMode:    "agent",
		RootCount:      1,
		HasGit:         true,
		WebSearch:      true,
		SpawnAllowlist: []string{"implementer"},
	}, TurnProjection{ProfileID: CoordinatorProfileID, Declared: true}); err == nil || !strings.Contains(err.Error(), "nonexistent_profile_xyz") {
		t.Fatalf("NewReader with missing worker tool profile must fail naming nonexistent_profile_xyz, got %v", err)
	}
}

func TestOfferedExtraToolAdmittedOnlyForProfileHas(t *testing.T) {
	t.Parallel()
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		t.Fatalf("CatalogForConsumers: %v", err)
	}
	vocab, err := BuildReaderFactVocabulary(eff)
	if err != nil {
		t.Fatalf("BuildReaderFactVocabulary: %v", err)
	}
	const extraOffer = "custom_extra_tool"
	if vocab.Tools[extraOffer] || vocab.ReceiptTools[extraOffer] {
		t.Fatalf("test fixture precondition: %s must be outside stock vocab.Tools and vocab.ReceiptTools", extraOffer)
	}
	regs := []ReaderBindingRegistration{
		NewReaderFamilyBinding(ReaderFamilyProfileHas,
			ReaderFactSource{Symbol: "test.profile_has", Kind: ReaderSourceCatalog},
			ReaderApplicability{AllRoles: true}, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderFamilyBinding(ReaderFamilyProfileCanRequest,
			ReaderFactSource{Symbol: "test.profile_can_request", Kind: ReaderSourceCatalog},
			ReaderApplicability{AllRoles: true}, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderFamilyBinding(ReaderFamilyReceiptKind,
			ReaderFactSource{Symbol: "test.receipt_kind", Kind: ReaderSourceCatalog},
			ReaderApplicability{AllRoles: true}, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
	}
	set, err := AssembleReaderBindings(vocab, regs, ReaderAssemblyOptions{RequireComplete: false})
	if err != nil {
		t.Fatalf("AssembleReaderBindings: %v", err)
	}

	// Publisher with offered extra tool: admitted ONLY for ReaderFamilyProfileHas.
	pub, err := set.NewPublisher(ReaderRoleWorker)
	if err != nil {
		t.Fatalf("NewPublisher: %v", err)
	}
	pub.allowOfferedTools(map[string]bool{extraOffer: true})

	hasSrc, err := pub.ForSource("test.profile_has")
	if err != nil {
		t.Fatalf("ForSource(profile_has): %v", err)
	}
	if err := PublishReaderFamilyMember(hasSrc, ReaderFamilyProfileHas, extraOffer, true); err != nil {
		t.Fatalf("expected valid offered extra tool %s to be accepted for profile_has: %v", extraOffer, err)
	}

	canReqSrc, err := pub.ForSource("test.profile_can_request")
	if err != nil {
		t.Fatalf("ForSource(profile_can_request): %v", err)
	}
	if err := PublishReaderFamilyMember(canReqSrc, ReaderFamilyProfileCanRequest, extraOffer, true); err == nil {
		t.Fatalf("expected out-of-catalog offer %s to be refused for profile_can_request, got nil", extraOffer)
	}

	receiptSrc, err := pub.ForSource("test.receipt_kind")
	if err != nil {
		t.Fatalf("ForSource(receipt_kind): %v", err)
	}
	if err := PublishReaderFamilyMember(receiptSrc, ReaderFamilyReceiptKind, extraOffer, "survey"); err == nil {
		t.Fatalf("expected out-of-catalog offer %s to be refused for receipt_kind, got nil", extraOffer)
	}
	offeredProjected := map[string]any{}
	pub.ApplyTo(offeredProjected)
	if _, ok := readReaderFamilyMember(offeredProjected, ReaderFamilyProfileCanRequest, extraOffer); ok {
		t.Fatalf("refused out-of-catalog offer %s must not be published for profile_can_request", extraOffer)
	}
	if _, ok := readReaderFamilyMember(offeredProjected, ReaderFamilyReceiptKind, extraOffer); ok {
		t.Fatalf("refused out-of-catalog offer %s must not be published for receipt_kind", extraOffer)
	}

	// Fresh publisher without allowOfferedTools must refuse the same out-of-catalog offer.
	freshPub, err := set.NewPublisher(ReaderRoleWorker)
	if err != nil {
		t.Fatalf("NewPublisher(fresh): %v", err)
	}
	freshHasSrc, err := freshPub.ForSource("test.profile_has")
	if err != nil {
		t.Fatalf("ForSource(fresh profile_has): %v", err)
	}
	if err := PublishReaderFamilyMember(freshHasSrc, ReaderFamilyProfileHas, extraOffer, true); err == nil {
		t.Fatalf("expected fresh publisher to refuse out-of-catalog offer %s for profile_has, got nil", extraOffer)
	}
	freshProjected := map[string]any{}
	freshPub.ApplyTo(freshProjected)
	if _, ok := readReaderFamilyMember(freshProjected, ReaderFamilyProfileHas, extraOffer); ok {
		t.Fatalf("refused out-of-catalog offer %s must not be published on fresh publisher", extraOffer)
	}
}

func assertReaderScalar[T comparable](t *testing.T, vars map[string]any, key ReaderScalarKey[T], want T) {
	t.Helper()
	raw, ok := conditions.DotPathGet(vars, key.Name)
	if !ok {
		t.Fatalf("scalar %s missing in vars", key.Name)
	}
	got, ok := raw.(T)
	if !ok {
		t.Fatalf("scalar %s has type %T, want %T", key.Name, raw, want)
	}
	if got != want {
		t.Fatalf("scalar %s = %v, want %v", key.Name, got, want)
	}
}

func readReaderFamilyMember[T any](vars map[string]any, fam ReaderFamilyKey[T], member string) (T, bool) {
	var zero T
	if fam.Nested {
		if m, ok := vars[fam.Prefix].(map[string]T); ok {
			v, exists := m[member]
			return v, exists
		}
		if m, ok := vars[fam.Prefix].(map[string]any); ok {
			v, exists := m[member].(T)
			return v, exists
		}
		return zero, false
	}
	v, ok := vars[fam.Prefix+member].(T)
	return v, ok
}
