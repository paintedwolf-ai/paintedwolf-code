package hostfacts

import (
	"maps"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// TestReaderFamiliesDomainAndShadowing exercises every declared Reader
// families over valid and out-of-domain members, enforces occurrence shadowing
// rejection in prompts.Vars, enforces role applicability, and verifies stock
// versus extension template vocabulary diagnostics.
func TestReaderFamiliesDomainAndShadowing(t *testing.T) {
	t.Parallel()
	eff, err := extpacks.CatalogForConsumers()
	contractcheck.FailErr(t, "load effective catalog", err)
	vocab, err := prompts.BuildReaderFactVocabulary(eff)
	contractcheck.FailErr(t, "build reader fact vocabulary", err)
	bindings, err := prompts.HostReaderBindings(eff)
	contractcheck.FailErr(t, "assemble host reader bindings", err)

	t.Run("all_six_families_accept_domain_members_and_reject_out_of_domain", func(t *testing.T) {
		t.Parallel()
		pub, err := bindings.NewPublisher(prompts.ReaderRoleCoordinator)
		contractcheck.FailErr(t, "new coordinator publisher", err)

		firstKey := func(m map[string]bool) string {
			keys := make([]string, 0, len(m))
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			if len(keys) == 0 {
				return ""
			}
			return keys[0]
		}

		validTool := firstKey(vocab.Tools)
		validReceiptTool := firstKey(vocab.ReceiptTools)
		validEvidence := firstKey(vocab.EvidenceKinds)
		validSkill := firstKey(vocab.Skills)
		programs := toolcontract.DeclaredCommandPrograms()
		sort.Strings(programs)
		if len(programs) == 0 {
			t.Fatal("expected at least one declared command program")
		}
		validProgram := programs[0]

		// 1. profile_has_{tool} (flat bool)
		profileHasSrc := mustFamilySource(t, bindings, pub, prompts.ReaderFamilyProfileHas.Pattern)
		contractcheck.FailErr(t, "publish valid profile_has", prompts.PublishReaderFamilyMember(profileHasSrc, prompts.ReaderFamilyProfileHas, validTool, true))
		if err := prompts.PublishReaderFamilyMember(profileHasSrc, prompts.ReaderFamilyProfileHas, "undeclared_tool_xyz", true); err == nil {
			t.Fatal("profile_has must reject out-of-domain tool member")
		}

		// 2. profile_can_request.{tool} (nested bool)
		canReqSrc := mustFamilySource(t, bindings, pub, prompts.ReaderFamilyProfileCanRequest.Pattern)
		contractcheck.FailErr(t, "publish valid profile_can_request", prompts.PublishReaderFamilyMember(canReqSrc, prompts.ReaderFamilyProfileCanRequest, validTool, true))
		if err := prompts.PublishReaderFamilyMember(canReqSrc, prompts.ReaderFamilyProfileCanRequest, "undeclared_tool_xyz", true); err == nil {
			t.Fatal("profile_can_request must reject out-of-domain tool member")
		}

		// 3. mints.{kind} (nested bool)
		mintsSrc := mustFamilySource(t, bindings, pub, prompts.ReaderFamilyMints.Pattern)
		contractcheck.FailErr(t, "publish valid mints", prompts.PublishReaderFamilyMember(mintsSrc, prompts.ReaderFamilyMints, validEvidence, true))
		if err := prompts.PublishReaderFamilyMember(mintsSrc, prompts.ReaderFamilyMints, "undeclared_evidence_xyz", true); err == nil {
			t.Fatal("mints must reject out-of-domain evidence kind")
		}

		// 4. receipt_kind.{tool} (nested string)
		receiptSrc := mustFamilySource(t, bindings, pub, prompts.ReaderFamilyReceiptKind.Pattern)
		contractcheck.FailErr(t, "publish valid receipt_kind", prompts.PublishReaderFamilyMember(receiptSrc, prompts.ReaderFamilyReceiptKind, validReceiptTool, "survey"))
		if err := prompts.PublishReaderFamilyMember(receiptSrc, prompts.ReaderFamilyReceiptKind, "undeclared_tool_xyz", "survey"); err == nil {
			t.Fatal("receipt_kind must reject out-of-domain tool member")
		}

		// 5. agent_has_skill_{skill} (flat bool)
		skillSrc := mustFamilySource(t, bindings, pub, prompts.ReaderFamilyAgentHasSkill.Pattern)
		contractcheck.FailErr(t, "publish valid agent_has_skill", prompts.PublishReaderFamilyMember(skillSrc, prompts.ReaderFamilyAgentHasSkill, validSkill, true))
		if err := prompts.PublishReaderFamilyMember(skillSrc, prompts.ReaderFamilyAgentHasSkill, "undeclared_skill_xyz", true); err == nil {
			t.Fatal("agent_has_skill must reject out-of-domain skill member")
		}

		// 6. can_run.{program} (nested bool)
		canRunSrc := mustFamilySource(t, bindings, pub, prompts.ReaderFamilyCanRun.Pattern)
		contractcheck.FailErr(t, "publish valid can_run", prompts.PublishReaderFamilyMember(canRunSrc, prompts.ReaderFamilyCanRun, validProgram, true))
		if err := prompts.PublishReaderFamilyMember(canRunSrc, prompts.ReaderFamilyCanRun, "undeclared_program_xyz", true); err == nil {
			t.Fatal("can_run must reject out-of-domain command program")
		}

		// 7. can_read.{table} (nested bool)
		validRelation := string(recordrelations.All()[0].Name)
		canReadSrc := mustFamilySource(t, bindings, pub, prompts.ReaderFamilyCanRead.Pattern)
		contractcheck.FailErr(t, "publish valid can_read", prompts.PublishReaderFamilyMember(canReadSrc, prompts.ReaderFamilyCanRead, validRelation, true))
		if err := prompts.PublishReaderFamilyMember(canReadSrc, prompts.ReaderFamilyCanRead, "undeclared_relation_xyz", true); err == nil {
			t.Fatal("can_read must reject an out-of-domain relation")
		}

		// 8. can_write.{operation} (nested bool)
		validOperation := prompts.RecordOperationFacts()[0]
		canWriteSrc := mustFamilySource(t, bindings, pub, prompts.ReaderFamilyCanWrite.Pattern)
		contractcheck.FailErr(t, "publish valid can_write", prompts.PublishReaderFamilyMember(canWriteSrc, prompts.ReaderFamilyCanWrite, validOperation, true))
		if err := prompts.PublishReaderFamilyMember(canWriteSrc, prompts.ReaderFamilyCanWrite, "undeclared_operation_xyz", true); err == nil {
			t.Fatal("can_write must reject an undeclared record operation")
		}
		formSrc := mustFamilySource(t, bindings, pub, prompts.ReaderFamilyRowForm.Pattern)
		contractcheck.FailErr(t, "publish valid row_form", prompts.PublishReaderFamilyMember(formSrc, prompts.ReaderFamilyRowForm, "deliveries_summary", "text"))
		if err := prompts.PublishReaderFamilyMember(formSrc, prompts.ReaderFamilyRowForm, "undeclared_column_xyz", "text"); err == nil {
			t.Fatal("row_form must reject a column that no writable row schema declares")
		}
		exampleSrc := mustFamilySource(t, bindings, pub, prompts.ReaderFamilyTaughtExample.Pattern)
		contractcheck.FailErr(t, "publish valid taught_example", prompts.PublishReaderFamilyMember(exampleSrc, prompts.ReaderFamilyTaughtExample, "read_numbered_slice", "cat -n FILE | sed -n 'A,Bp'"))
		if err := prompts.PublishReaderFamilyMember(exampleSrc, prompts.ReaderFamilyTaughtExample, "undeclared_example_xyz", "echo x"); err == nil {
			t.Fatal("taught_example must reject an undeclared example id")
		}

		// Verify flat vs nested projection through typed ReadMember accessors.
		projected := pub.Project()
		exercisedFamilies := map[string]bool{
			prompts.ReaderFamilyProfileHas.Pattern:        true,
			prompts.ReaderFamilyProfileCanRequest.Pattern: true,
			prompts.ReaderFamilyMints.Pattern:             true,
			prompts.ReaderFamilyReceiptKind.Pattern:       true,
			prompts.ReaderFamilyAgentHasSkill.Pattern:     true,
			prompts.ReaderFamilyCanRun.Pattern:            true,
			prompts.ReaderFamilyCanRead.Pattern:           true,
			prompts.ReaderFamilyCanWrite.Pattern:          true,
			prompts.ReaderFamilyRowForm.Pattern:           true,
			prompts.ReaderFamilyTaughtExample.Pattern:     true,
		}
		for _, fam := range vocab.Families {
			if !exercisedFamilies[fam.Pattern] {
				t.Errorf("declared reader family %q has no behavioral domain test coverage", fam.Pattern)
			}
		}
		if v, ok := prompts.ReaderFamilyProfileHas.ReadMember(projected, validTool); !ok || !v {
			t.Fatalf("flat profile_has_%s missing or false in projection", validTool)
		}
		if v, ok := prompts.ReaderFamilyProfileCanRequest.ReadMember(projected, validTool); !ok || !v {
			t.Fatalf("nested profile_can_request.%s missing or false in projection", validTool)
		}
		if v, ok := prompts.ReaderFamilyMints.ReadMember(projected, validEvidence); !ok || !v {
			t.Fatalf("nested mints.%s missing or false in projection", validEvidence)
		}
		if v, ok := prompts.ReaderFamilyReceiptKind.ReadMember(projected, validReceiptTool); !ok || v != "survey" {
			t.Fatalf("nested receipt_kind.%s = %q (ok=%v), want survey", validReceiptTool, v, ok)
		}
		if v, ok := prompts.ReaderFamilyAgentHasSkill.ReadMember(projected, validSkill); !ok || !v {
			t.Fatalf("flat agent_has_skill_%s missing or false in projection", validSkill)
		}
		if v, ok := prompts.ReaderFamilyCanRun.ReadMember(projected, validProgram); !ok || !v {
			t.Fatalf("nested can_run.%s missing or false in projection", validProgram)
		}
		if v, ok := prompts.ReaderFamilyCanRead.ReadMember(projected, validRelation); !ok || !v {
			t.Fatalf("nested can_read.%s missing or false in projection", validRelation)
		}
		if v, ok := prompts.ReaderFamilyCanWrite.ReadMember(projected, validOperation); !ok || !v {
			t.Fatalf("nested can_write.%s missing or false in projection", validOperation)
		}
	})

	t.Run("occurrence_keys_cannot_shadow_declared_or_reserved_reader_facts", func(t *testing.T) {
		t.Parallel()
		reader, err := prompts.DeclaredReader(eff, prompts.CoordinatorProfileID)
		contractcheck.FailErr(t, "declared coordinator reader", err)

		shadowAttempts := []string{
			"has_git",
			"session_mode",
			"caps.vision",
			"profile_has_read_file",
			"agent_has_skill_review",
			"can_run.git",
			"mints.survey",
			"receipt_kind.read_file",
			"profile_can_request.read_file",
		}
		for _, key := range shadowAttempts {
			if _, err := prompts.Vars(reader, map[string]any{key: "spoofed"}); err == nil {
				t.Errorf("prompts.Vars must reject shadowing occurrence key %q", key)
			}
		}

		// Non-colliding template-local occurrence parameter succeeds.
		vars, err := prompts.Vars(reader, map[string]any{"template_local_note": "ok"})
		contractcheck.FailErr(t, "prompts.Vars with template-local key", err)
		if vars["template_local_note"] != "ok" {
			t.Fatalf("template_local_note = %v, want ok", vars["template_local_note"])
		}
	})

	t.Run("role_specific_bindings_reject_wrong_role_source", func(t *testing.T) {
		t.Parallel()
		// surface_card_label has disjoint coordinator vs worker sources; verify
		// the coordinator source symbol cannot publish into a worker publisher.
		regs := bindings.ScalarBindings(prompts.ReaderFactSurfaceCardLabel.Name)
		coordSymbol := ""
		for _, reg := range regs {
			for _, role := range reg.Applicability.Roles {
				if role == prompts.ReaderRoleCoordinator {
					coordSymbol = reg.Source.Symbol
				}
			}
		}
		if coordSymbol == "" {
			t.Fatal("expected coordinator-specific binding for surface_card_label")
		}
		workerPub, err := bindings.NewPublisher(prompts.ReaderRoleWorker)
		contractcheck.FailErr(t, "new worker publisher", err)
		coordSrc, err := workerPub.ForSource(coordSymbol)
		contractcheck.FailErr(t, "ForSource coordinator symbol on worker publisher", err)
		if err := prompts.PublishReaderScalar(coordSrc, prompts.ReaderFactSurfaceCardLabel, "spoofed-card"); err == nil {
			t.Fatal("coordinator source must be rejected when publishing surface_card_label on worker publisher")
		}
	})

	t.Run("stock_vs_extension_template_diagnostics_preserve_separate_contracts", func(t *testing.T) {
		t.Parallel()
		// Extension pack referencing an undeclared reserved reader fact produces a diagnostic note (not a hard error).
		extCat := cloneCatalogWithTemplate(eff, "third-party/ext", "agents/prompts/ext-test", "{% if profile_has_nonexistent_tool %}hi{% endif %}")
		notes, err := prompts.CheckTemplateVocabulary(extCat)
		contractcheck.FailErr(t, "CheckTemplateVocabulary(extension)", err)
		if len(notes) == 0 || !strings.Contains(strings.Join(notes, "\n"), "profile_has_nonexistent_tool") {
			t.Fatalf("expected extension diagnostic note naming profile_has_nonexistent_tool, got notes=%v", notes)
		}

		// Stock pack referencing an undeclared reserved reader fact returns a hard error.
		stockCat := cloneCatalogWithTemplate(eff, "painted-wolf/platform", "agents/prompts/stock-test", "{% if profile_has_nonexistent_tool %}hi{% endif %}")
		if _, err := prompts.CheckTemplateVocabulary(stockCat); err == nil || !strings.Contains(err.Error(), "profile_has_nonexistent_tool") {
			t.Fatalf("expected stock hard error naming profile_has_nonexistent_tool, got err=%v", err)
		}
	})
}

func mustFamilySource(t *testing.T, bindings *prompts.ReaderBindingSet, pub *prompts.ReaderPublisher, pattern string) *prompts.ReaderSourcePublisher {
	t.Helper()
	regs := bindings.FamilyBindings(pattern)
	if len(regs) == 0 {
		t.Fatalf("no family binding registered for %q", pattern)
	}
	src, err := pub.ForSource(regs[0].Source.Symbol)
	contractcheck.FailErr(t, "ForSource "+pattern, err)
	return src
}

func cloneCatalogWithTemplate(base *extpacks.EffectiveCatalog, packID, unitID, content string) *extpacks.EffectiveCatalog {
	cloned := *base
	cloned.Revision = base.Revision + "-tpl-" + unitID + "-" + packID
	cloned.Loaded = make(map[string]extpacks.UnitEffective, len(base.Loaded)+1)
	maps.Copy(cloned.Loaded, base.Loaded)
	extpackstest.AddMarkdown(&cloned, packID, unitID, content)
	return &cloned
}
