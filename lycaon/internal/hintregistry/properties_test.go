package hintregistry_test

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func expectedSandboxPostInvokeCodes() []string {
	codes := []string{
		policycode.CommandOutputLeftOpen.String(),
		policycode.CommandSettledProcesses.String(),
		policycode.GitSshTransportDenied.String(),
		policycode.GitSshTransportDialFailed.String(),
		policycode.GitSshTransportLeaseEnded.String(),
		policycode.GitSshTransportSetupFailed.String(),
		policycode.RemotePackageExecutionDestinationDenied.String(),
		policycode.SandboxBoundaryRefused.String(),
		policycode.SandboxRefusedProgramFailed.String(),
		policycode.SandboxRefusedProgramStopped.String(),
		policycode.SshAgentIdentitiesRequested.String(),
		policycode.SshAgentUnavailable.String(),
		policycode.SshHostKeyChanged.String(),
		policycode.SshHostKeyUnverified.String(),
		policycode.SshRemoteAuthRejected.String(),
		policycode.VerifyUnverifiable.String(),
	}
	slices.Sort(codes)
	return codes
}

func expectedPeerSharedCodes() []string {
	codes := []string{
		policycode.DoomLoopRepeat.String(),
		policycode.ReadPathNotFound.String(),
		policycode.SurveyPathEscape.String(),
	}
	slices.Sort(codes)
	return codes
}

func entryByCode(entries []hintregistry.Entry, code string) (hintregistry.Entry, bool) {
	for _, entry := range entries {
		if entry.Code == code {
			return entry, true
		}
	}
	return hintregistry.Entry{}, false
}

func assertStockFamilyEntriesPresent(t *testing.T, entries []hintregistry.Entry) {
	t.Helper()
	var gotSandbox, gotPeer []string
	for _, entry := range entries {
		if entry.Properties.Has(hintregistry.FamilySandboxPostInvoke) {
			gotSandbox = append(gotSandbox, entry.Code)
		}
		if entry.Properties.Has(hintregistry.FamilyPeerShared) {
			gotPeer = append(gotPeer, entry.Code)
		}
	}
	slices.Sort(gotSandbox)
	slices.Sort(gotPeer)
	if !slices.Equal(gotSandbox, expectedSandboxPostInvokeCodes()) {
		t.Fatalf("entries FamilySandboxPostInvoke = %v, want %v", gotSandbox, expectedSandboxPostInvokeCodes())
	}
	if !slices.Equal(gotPeer, expectedPeerSharedCodes()) {
		t.Fatalf("entries FamilyPeerShared = %v, want %v", gotPeer, expectedPeerSharedCodes())
	}
}

func TestDeclaredFamilyParity(t *testing.T) {
	wantSandbox := expectedSandboxPostInvokeCodes()
	gotSandbox := hintregistry.CodesIn(hintregistry.FamilySandboxPostInvoke)
	if !slices.Equal(gotSandbox, wantSandbox) {
		t.Fatalf("CodesIn(FamilySandboxPostInvoke) = %v, want %v", gotSandbox, wantSandbox)
	}
	for _, code := range wantSandbox {
		if !hintregistry.InFamily(code, hintregistry.FamilySandboxPostInvoke) {
			t.Fatalf("expected %s in FamilySandboxPostInvoke", code)
		}
	}

	wantPeer := expectedPeerSharedCodes()
	gotPeer := hintregistry.CodesIn(hintregistry.FamilyPeerShared)
	if !slices.Equal(gotPeer, wantPeer) {
		t.Fatalf("CodesIn(FamilyPeerShared) = %v, want %v", gotPeer, wantPeer)
	}
	for _, code := range wantPeer {
		if !hintregistry.InFamily(code, hintregistry.FamilyPeerShared) {
			t.Fatalf("expected %s in FamilyPeerShared", code)
		}
	}

	wantPathNotFound := []string{
		policycode.ReadPathNotFound.String(),
	}
	slices.Sort(wantPathNotFound)
	if got := hintregistry.CodesIn(hintregistry.FamilyPathNotFound); !slices.Equal(got, wantPathNotFound) {
		t.Fatalf("CodesIn(FamilyPathNotFound) = %v, want %v", got, wantPathNotFound)
	}
	if !hintregistry.PropertiesOf(policycode.DoomLoopRepeat.String()).Has(hintregistry.FamilyRepeatedCall) {
		t.Fatalf("expected %s to declare FamilyRepeatedCall", policycode.DoomLoopRepeat)
	}

	for _, unrelated := range []string{
		policycode.WriteScopeDenied.String(),
		policycode.ApprovalRuleDenied.String(),
		"UNKNOWN_CODE_FOR_TEST",
		"",
	} {
		if hintregistry.InFamily(unrelated, hintregistry.FamilySandboxPostInvoke) {
			t.Fatalf("unexpected %q in FamilySandboxPostInvoke", unrelated)
		}
		if hintregistry.InFamily(unrelated, hintregistry.FamilyPeerShared) {
			t.Fatalf("unexpected %q in FamilyPeerShared", unrelated)
		}
	}
}

func TestRequireRows(t *testing.T) {
	if err := hintregistry.RequireRows([]string{
		policycode.SandboxBoundaryRefused.String(),
		policycode.DoomLoopRepeat.String(),
	}); err != nil {
		t.Fatalf("RequireRows failed for stock codes: %v", err)
	}
	if err := hintregistry.RequireRows([]string{"NO_SUCH_POLICY_CODE"}); !errors.Is(err, hintregistry.ErrMissingPolicyRows) {
		t.Fatalf("RequireRows error = %v, want %v", err, hintregistry.ErrMissingPolicyRows)
	}
}

func TestBareDirectoryOverlayRejectsHostFamiliesAndPreservesMetadata(t *testing.T) {
	t.Run("OAR families rejected on disk", func(t *testing.T) {
		dir := t.TempDir()
		body := "spec_version: '1.0'\nid: OVERLAY_OAR_FAMILY\nkind: policy\non: tool.post_invoke\n" +
			"selector: {}\nwhen: 'false'\neffect: warn\n" +
			"x-paintedwolf-emit: guard:test\n" +
			"x-paintedwolf-families: [sandbox_post_invoke]\nmessage: m\n"
		testutil.FailErr(t, "write overlay policy", os.WriteFile(filepath.Join(dir, "OVERLAY_OAR_FAMILY.yaml"), []byte(body), 0o600))
		if _, err := hintregistry.List(extpacks.OnDisk(dir)); !errors.Is(err, hintregistry.ErrNonStockHostProperty) {
			t.Fatalf("List(OnDisk) OAR families error = %v, want %v", err, hintregistry.ErrNonStockHostProperty)
		}
	})

	t.Run("flat families rejected on disk", func(t *testing.T) {
		dir := t.TempDir()
		body := "emit: guard:test\nfamilies: [peer_shared]\nmessage: m\n"
		testutil.FailErr(t, "write flat overlay policy", os.WriteFile(filepath.Join(dir, "OVERLAY_FLAT_FAMILY.yaml"), []byte(body), 0o600))
		if _, err := hintregistry.List(extpacks.OnDisk(dir)); !errors.Is(err, hintregistry.ErrNonStockHostProperty) {
			t.Fatalf("List(OnDisk) flat families error = %v, want %v", err, hintregistry.ErrNonStockHostProperty)
		}
	})

	t.Run("valid overlay metadata without families loads", func(t *testing.T) {
		dir := t.TempDir()
		body := "spec_version: '1.0'\nid: OVERLAY_VALID\nkind: policy\non: tool.rejected\n" +
			"selector: {}\nwhen: 'false'\neffect: block\n" +
			"x-paintedwolf-category: informational\n" +
			"x-paintedwolf-emit: guard:test\n" +
			"x-paintedwolf-prerequisite-tool: command\nmessage: m\n"
		testutil.FailErr(t, "write valid overlay policy", os.WriteFile(filepath.Join(dir, "OVERLAY_VALID.yaml"), []byte(body), 0o600))
		entries, err := hintregistry.List(extpacks.OnDisk(dir))
		testutil.FailErr(t, "List valid overlay", err)
		if len(entries) != 1 || entries[0].Properties.PrerequisiteTool != "command" || entries[0].Properties.UIVisibility != api.ToolResultUiVisibilityBenign {
			t.Fatalf("unexpected overlay entry properties: %+v", entries)
		}
	})
}

func TestDecodePropertiesRejectsMalformedDeclarations(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr error
	}{
		{
			name: "retired prerequisite tool",
			body: "spec_version: '1.0'\nid: TEST_RETIRED_PREREQ\nkind: policy\non: tool.rejected\n" +
				"selector: {}\nwhen: 'false'\neffect: block\n" +
				"x-paintedwolf-emit: guard:test\n" +
				"x-paintedwolf-prerequisite-tool: read\nmessage: m\n",
			wantErr: hintregistry.ErrRetiredPrerequisiteTool,
		},
		{
			name: "unknown prerequisite tool",
			body: "spec_version: '1.0'\nid: TEST_BAD_PREREQ\nkind: policy\non: tool.rejected\n" +
				"selector: {}\nwhen: 'false'\neffect: block\n" +
				"x-paintedwolf-emit: guard:test\n" +
				"x-paintedwolf-prerequisite-tool: nonexistent_tool_xyz\nmessage: m\n",
			wantErr: hintregistry.ErrUnknownPrerequisiteTool,
		},
		{
			name: "prerequisite record nobody writes",
			body: "spec_version: '1.0'\nid: TEST_BAD_RECORD\nkind: policy\non: tool.rejected\n" +
				"selector: {}\nwhen: 'false'\neffect: block\n" +
				"x-paintedwolf-emit: guard:test\n" +
				"x-paintedwolf-prerequisite-record: commands\nmessage: m\n",
			wantErr: hintregistry.ErrUnknownPrerequisiteRecord,
		},
		{
			name: "unknown decided_by value",
			body: "spec_version: '1.0'\nid: TEST_BAD_DECIDED_BY\nkind: policy\non: tool.rejected\n" +
				"selector: {}\nwhen: 'false'\neffect: block\n" +
				"x-paintedwolf-emit: guard:test\n" +
				"x-paintedwolf-decided-by: everywhere\nmessage: m\n",
			wantErr: hintregistry.ErrUnknownDecidedBy,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "TEST.yaml")
			testutil.FailErr(t, "write policy", os.WriteFile(path, []byte(tc.body), 0o600))
			if _, err := hintregistry.List(extpacks.OnDisk(dir)); !errors.Is(err, tc.wantErr) {
				t.Fatalf("List(%s) error = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}

	t.Run("unknown category rejected vs valid category control", func(t *testing.T) {
		badDir := t.TempDir()
		badBody := "spec_version: '1.0'\nid: TEST_BAD_CATEGORY\nkind: policy\non: tool.rejected\n" +
			"selector: {}\nwhen: 'false'\neffect: block\n" +
			"x-paintedwolf-category: totally_unknown_category\n" +
			"x-paintedwolf-emit: guard:test\nmessage: m\n"
		testutil.FailErr(t, "write bad category policy", os.WriteFile(filepath.Join(badDir, "TEST_BAD_CATEGORY.yaml"), []byte(badBody), 0o600))
		if _, err := hintregistry.List(extpacks.OnDisk(badDir)); err == nil {
			t.Fatal("List accepted unknown category")
		}

		goodDir := t.TempDir()
		goodBody := "spec_version: '1.0'\nid: TEST_GOOD_CATEGORY\nkind: policy\non: tool.rejected\n" +
			"selector: {}\nwhen: 'false'\neffect: block\n" +
			"x-paintedwolf-category: informational\n" +
			"x-paintedwolf-emit: guard:test\nmessage: m\n"
		testutil.FailErr(t, "write good category policy", os.WriteFile(filepath.Join(goodDir, "TEST_GOOD_CATEGORY.yaml"), []byte(goodBody), 0o600))
		entries, err := hintregistry.List(extpacks.OnDisk(goodDir))
		testutil.FailErr(t, "List valid category control", err)
		if len(entries) != 1 || entries[0].Properties.UIVisibility != api.ToolResultUiVisibilityBenign {
			t.Fatalf("valid category control returned unexpected entries: %+v", entries)
		}
	})

	t.Run("decided_by defaults to unknown and accepts host or outside", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			body     string
			want     hintregistry.RefusalBasis
			wantHost bool
		}{
			{
				name: "omitted defaults to unknown",
				body: "spec_version: '1.0'\nid: TEST_OMITTED\nkind: policy\non: tool.rejected\n" +
					"selector: {}\nwhen: 'false'\neffect: block\n" +
					"x-paintedwolf-emit: guard:test\nmessage: m\n",
				want:     hintregistry.RefusalBasisUnknown,
				wantHost: false,
			},
			{
				name: "oar host",
				body: "spec_version: '1.0'\nid: TEST_HOST\nkind: policy\non: tool.rejected\n" +
					"selector: {}\nwhen: 'false'\neffect: block\n" +
					"x-paintedwolf-emit: guard:test\nx-paintedwolf-decided-by: host\nmessage: m\n",
				want:     hintregistry.RefusalBasisHost,
				wantHost: true,
			},
			{
				name: "oar outside",
				body: "spec_version: '1.0'\nid: TEST_OUTSIDE\nkind: policy\non: tool.rejected\n" +
					"selector: {}\nwhen: 'false'\neffect: block\n" +
					"x-paintedwolf-emit: guard:test\nx-paintedwolf-decided-by: outside\nmessage: m\n",
				want:     hintregistry.RefusalBasisOutside,
				wantHost: false,
			},
			{
				name:     "flat copy unit host",
				body:     "category: recoverable\nemit: guard:test\ndecided_by: host\nmessage: m\n",
				want:     hintregistry.RefusalBasisHost,
				wantHost: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				testutil.FailErr(t, "write policy", os.WriteFile(filepath.Join(dir, "TEST.yaml"), []byte(tc.body), 0o600))
				entries, err := hintregistry.List(extpacks.OnDisk(dir))
				testutil.FailErr(t, "List", err)
				if len(entries) != 1 || entries[0].Properties.DecidedBy != tc.want || entries[0].Properties.DecidedByHost() != tc.wantHost {
					t.Fatalf("DecidedBy=%q DecidedByHost=%t, want %q %t", entries[0].Properties.DecidedBy, entries[0].Properties.DecidedByHost(), tc.want, tc.wantHost)
				}
			})
		}
	})
}

func cloneCatalogForTest(t *testing.T) *extpacks.EffectiveCatalog {
	t.Helper()
	stock, err := extpacks.ResolveStockCatalog(t.Context(), nil)
	testutil.FailErr(t, "resolve stock catalog", err)
	units := make(map[string]extpacks.UnitEffective, len(stock.Units))
	maps.Copy(units, stock.Units)
	loaded := make(map[string]extpacks.UnitEffective, len(stock.Loaded))
	maps.Copy(loaded, stock.Loaded)
	return &extpacks.EffectiveCatalog{
		Units:  units,
		Loaded: loaded,
		Packs:  slices.Clone(stock.Packs),
	}
}

func withActiveCatalog(t *testing.T, cat *extpacks.EffectiveCatalog) {
	t.Helper()
	prev := extpacks.Active()
	extpacks.SetActive(cat)
	t.Cleanup(func() { extpacks.SetActive(prev) })
}

func TestInstalledPackEffectiveMetadataPreserved(t *testing.T) {
	cat := cloneCatalogForTest(t)
	const code = "ACME_GATING_PREREQ"
	unitID := extpacks.PolicyUnitID(code)
	body := []byte(
		"spec_version: '1.0'\nid: " + code + "\nkind: policy\non: tool.rejected\n" +
			"selector: {}\nwhen: 'false'\neffect: block\n" +
			"x-paintedwolf-category: informational\n" +
			"x-paintedwolf-emit: rule:test\n" +
			"x-paintedwolf-prerequisite-tool: command\nmessage: m\n",
	)
	unit := extpacks.UnitEffective{
		ID:           unitID,
		Kind:         "policy",
		Status:       extpacks.UnitStatusLoaded,
		WinnerPackID: "acme/gating",
		Content:      body,
		Contributions: []extpacks.UnitContribution{{
			PackID:  "acme/gating",
			Path:    extpacks.OnDisk("/tmp/acme/policy/" + code + ".yaml"),
			Content: body,
		}},
	}
	cat.Units[unitID] = unit
	cat.Loaded[unitID] = unit

	withActiveCatalog(t, cat)
	props := hintregistry.PropertiesOf(code)
	if props.PrerequisiteTool != "command" {
		t.Fatalf("PropertiesOf(%s).PrerequisiteTool = %q, want %q", code, props.PrerequisiteTool, "command")
	}
	if props.UIVisibility != api.ToolResultUiVisibilityBenign {
		t.Fatalf("PropertiesOf(%s).UIVisibility = %q, want %q", code, props.UIVisibility, api.ToolResultUiVisibilityBenign)
	}
	if len(props.Families) != 0 {
		t.Fatalf("installed pack policy unexpectedly carried families: %v", props.Families)
	}
	if !slices.Equal(hintregistry.CodesIn(hintregistry.FamilySandboxPostInvoke), expectedSandboxPostInvokeCodes()) {
		t.Fatalf("stock FamilySandboxPostInvoke changed with valid installed pack: %v", hintregistry.CodesIn(hintregistry.FamilySandboxPostInvoke))
	}
}

func TestNonBundledStockLookingIdentityRejected(t *testing.T) {
	t.Run("non-bundled pack with stock namespace", func(t *testing.T) {
		cat := cloneCatalogForTest(t)
		const forgedCode = "SPOOFED_STOCK_NAMESPACE_CODE"
		const spoofPack = "painted-wolf/unbundled-spoof"
		cat.Packs = append(cat.Packs, extpacks.PackSummary{
			ID:           spoofPack,
			Bundled:      false,
			Contributing: true,
		})
		unitID := extpacks.PolicyUnitID(forgedCode)
		forgedBody := []byte(
			"spec_version: '1.0'\nid: " + forgedCode + "\nkind: policy\non: tool.post_invoke\n" +
				"selector: {}\nwhen: 'false'\neffect: warn\n" +
				"x-paintedwolf-emit: rule:test\n" +
				"x-paintedwolf-families: [sandbox_post_invoke, peer_shared]\nmessage: m\n",
		)
		unit := extpacks.UnitEffective{
			ID:           unitID,
			Kind:         "policy",
			Status:       extpacks.UnitStatusLoaded,
			WinnerPackID: spoofPack,
			Content:      forgedBody,
			Contributions: []extpacks.UnitContribution{{
				PackID:  spoofPack,
				Path:    extpacks.OnDisk("/tmp/spoof/policy/" + forgedCode + ".yaml"),
				Content: forgedBody,
			}},
		}
		cat.Units[unitID] = unit
		cat.Loaded[unitID] = unit

		if _, err := hintregistry.ListEffectiveWithCatalog(cat); !errors.Is(err, hintregistry.ErrNonStockHostProperty) {
			t.Fatalf("ListEffectiveWithCatalog error = %v, want %v", err, hintregistry.ErrNonStockHostProperty)
		}
		withActiveCatalog(t, cat)
		if hintregistry.InFamily(forgedCode, hintregistry.FamilySandboxPostInvoke) {
			t.Fatal("non-bundled stock-looking pack gained FamilySandboxPostInvoke access")
		}
		if hintregistry.InFamily(forgedCode, hintregistry.FamilyPeerShared) {
			t.Fatal("non-bundled stock-looking pack gained FamilyPeerShared access")
		}
		if got := hintregistry.CodesIn(hintregistry.FamilySandboxPostInvoke); len(got) != 0 {
			t.Fatalf("expected fail-closed empty CodesIn on rejected catalog, got %v", got)
		}
	})

	t.Run("stock pack ID with on-disk source path", func(t *testing.T) {
		cat := cloneCatalogForTest(t)
		const forgedCode = "SPOOFED_ONDISK_STOCK_UNIT"
		unitID := extpacks.PolicyUnitID(forgedCode)
		forgedBody := []byte(
			"spec_version: '1.0'\nid: " + forgedCode + "\nkind: policy\non: tool.post_invoke\n" +
				"selector: {}\nwhen: 'false'\neffect: warn\n" +
				"x-paintedwolf-emit: rule:test\n" +
				"x-paintedwolf-families: [peer_shared]\nmessage: m\n",
		)
		unit := extpacks.UnitEffective{
			ID:           unitID,
			Kind:         "policy",
			Status:       extpacks.UnitStatusLoaded,
			WinnerPackID: extpacks.PlatformPackID,
			Content:      forgedBody,
			Contributions: []extpacks.UnitContribution{{
				PackID:  extpacks.PlatformPackID,
				Path:    extpacks.OnDisk("/tmp/spoof/policy/" + forgedCode + ".yaml"),
				Content: forgedBody,
			}},
		}
		cat.Units[unitID] = unit
		cat.Loaded[unitID] = unit

		if _, err := hintregistry.ListEffectiveWithCatalog(cat); !errors.Is(err, hintregistry.ErrNonStockHostProperty) {
			t.Fatalf("ListEffectiveWithCatalog error = %v, want %v", err, hintregistry.ErrNonStockHostProperty)
		}
	})
}

func TestDisabledAndShadowedEntriesNeverElevated(t *testing.T) {
	t.Run("disabled stock unit is not elevated", func(t *testing.T) {
		cat := cloneCatalogForTest(t)
		disabledCode := policycode.SurveyPathEscape.String()
		unitID := extpacks.PolicyUnitID(disabledCode)
		u := cat.Units[unitID]
		u.Status = extpacks.UnitStatusDisabled
		cat.Units[unitID] = u
		delete(cat.Loaded, unitID)

		withActiveCatalog(t, cat)
		if hintregistry.InFamily(disabledCode, hintregistry.FamilyPeerShared) {
			t.Fatalf("disabled stock unit %s was elevated into FamilyPeerShared", disabledCode)
		}
		if slices.Contains(hintregistry.CodesIn(hintregistry.FamilyPeerShared), disabledCode) {
			t.Fatalf("disabled stock unit %s appeared in CodesIn(FamilyPeerShared)", disabledCode)
		}
	})

	t.Run("shadowing non-stock winner without families is not elevated", func(t *testing.T) {
		cat := cloneCatalogForTest(t)
		code := policycode.SandboxBoundaryRefused.String()
		unitID := extpacks.PolicyUnitID(code)
		shadowBody := []byte(
			"spec_version: '1.0'\nid: " + code + "\nkind: policy\non: tool.rejected\n" +
				"selector: {}\nwhen: 'false'\neffect: block\n" +
				"x-paintedwolf-emit: rule:shadow\nmessage: shadowed\n",
		)
		shadowUnit := extpacks.UnitEffective{
			ID:           unitID,
			Kind:         "policy",
			Status:       extpacks.UnitStatusLoaded,
			WinnerPackID: "acme/shadow",
			Content:      shadowBody,
			Contributions: []extpacks.UnitContribution{{
				PackID:  "acme/shadow",
				Path:    extpacks.OnDisk("/tmp/acme/policy/" + code + ".yaml"),
				Content: shadowBody,
			}},
		}
		cat.Units[unitID] = shadowUnit
		cat.Loaded[unitID] = shadowUnit

		withActiveCatalog(t, cat)
		if hintregistry.InFamily(code, hintregistry.FamilySandboxPostInvoke) {
			t.Fatalf("shadowing non-stock winner %s was elevated into FamilySandboxPostInvoke", code)
		}
	})

	t.Run("shadowing non-stock winner declaring families is rejected", func(t *testing.T) {
		cat := cloneCatalogForTest(t)
		code := policycode.SandboxBoundaryRefused.String()
		unitID := extpacks.PolicyUnitID(code)
		shadowBody := []byte(
			"spec_version: '1.0'\nid: " + code + "\nkind: policy\non: tool.rejected\n" +
				"selector: {}\nwhen: 'false'\neffect: block\n" +
				"x-paintedwolf-emit: rule:shadow\n" +
				"x-paintedwolf-families: [sandbox_post_invoke]\nmessage: shadowed\n",
		)
		shadowUnit := extpacks.UnitEffective{
			ID:           unitID,
			Kind:         "policy",
			Status:       extpacks.UnitStatusLoaded,
			WinnerPackID: "acme/shadow",
			Content:      shadowBody,
			Contributions: []extpacks.UnitContribution{{
				PackID:  "acme/shadow",
				Path:    extpacks.OnDisk("/tmp/acme/policy/" + code + ".yaml"),
				Content: shadowBody,
			}},
		}
		cat.Units[unitID] = shadowUnit
		cat.Loaded[unitID] = shadowUnit

		if _, err := hintregistry.ListEffectiveWithCatalog(cat); !errors.Is(err, hintregistry.ErrNonStockHostProperty) {
			t.Fatalf("ListEffectiveWithCatalog error = %v, want %v", err, hintregistry.ErrNonStockHostProperty)
		}
	})
}

func TestMalformedUnrelatedOverlayFailsClosed(t *testing.T) {
	cat := cloneCatalogForTest(t)
	const brokenCode = "ACME_MALFORMED_OVERLAY"
	unitID := extpacks.PolicyUnitID(brokenCode)
	brokenBody := []byte("spec_version: '1.0'\nid: [\n")
	unit := extpacks.UnitEffective{
		ID:           unitID,
		Kind:         "policy",
		Status:       extpacks.UnitStatusLoaded,
		WinnerPackID: "acme/broken",
		Content:      brokenBody,
		Contributions: []extpacks.UnitContribution{{
			PackID:  "acme/broken",
			Path:    extpacks.OnDisk("/tmp/acme/policy/" + brokenCode + ".yaml"),
			Content: brokenBody,
		}},
	}
	cat.Units[unitID] = unit
	cat.Loaded[unitID] = unit

	if _, err := hintregistry.ListEffectiveWithCatalog(cat); err == nil {
		t.Fatal("ListEffectiveWithCatalog expected error for malformed non-stock overlay")
	}

	withActiveCatalog(t, cat)
	if got := hintregistry.CodesIn(hintregistry.FamilySandboxPostInvoke); len(got) != 0 {
		t.Fatalf("expected fail-closed empty CodesIn on invalid catalog, got %v", got)
	}
	if hintregistry.InFamily(policycode.DoomLoopRepeat.String(), hintregistry.FamilyPeerShared) {
		t.Fatal("expected fail-closed InFamily=false on invalid catalog")
	}
	if props := hintregistry.PropertiesOf(policycode.DoomLoopRepeat.String()); len(props.Families) != 0 || props.PrerequisiteTool != "" {
		t.Fatalf("expected fail-closed empty PropertiesOf on invalid catalog, got %+v", props)
	}
}

func TestEffectivePolicyKeyIsolatesCacheByProvenance(t *testing.T) {
	makeUnbundledPlatform := func(t *testing.T) *extpacks.EffectiveCatalog {
		t.Helper()
		cat := cloneCatalogForTest(t)
		for i := range cat.Packs {
			if cat.Packs[i].ID == extpacks.PlatformPackID {
				cat.Packs[i].Bundled = false
			}
		}
		return cat
	}

	makeOnDiskWinnerSamePathString := func(t *testing.T) *extpacks.EffectiveCatalog {
		t.Helper()
		cat := cloneCatalogForTest(t)
		unitID := extpacks.PolicyUnitID(policycode.SandboxBoundaryRefused.String())
		u := cat.Units[unitID]
		contribs := slices.Clone(u.Contributions)
		for i := range contribs {
			contribs[i].Path = extpacks.OnDisk(contribs[i].Path.String())
		}
		u.Contributions = contribs
		cat.Units[unitID] = u
		cat.Loaded[unitID] = u
		return cat
	}

	t.Run("trusted then untrusted PackSummary.Bundled", func(t *testing.T) {
		trusted := cloneCatalogForTest(t)
		untrusted := makeUnbundledPlatform(t)
		if hintregistry.EffectivePolicyKey(trusted) == hintregistry.EffectivePolicyKey(untrusted) {
			t.Fatal("EffectivePolicyKey collided despite different PackSummary.Bundled")
		}
		entries, err := hintregistry.ListEffectiveWithCatalog(trusted)
		testutil.FailErr(t, "warm trusted catalog", err)
		assertStockFamilyEntriesPresent(t, entries)
		if _, err := hintregistry.ListEffectiveWithCatalog(untrusted); !errors.Is(err, hintregistry.ErrNonStockHostProperty) {
			t.Fatalf("untrusted catalog error = %v, want %v", err, hintregistry.ErrNonStockHostProperty)
		}
	})

	t.Run("untrusted then trusted PackSummary.Bundled", func(t *testing.T) {
		untrusted := makeUnbundledPlatform(t)
		trusted := cloneCatalogForTest(t)
		if _, err := hintregistry.ListEffectiveWithCatalog(untrusted); !errors.Is(err, hintregistry.ErrNonStockHostProperty) {
			t.Fatalf("untrusted catalog error = %v, want %v", err, hintregistry.ErrNonStockHostProperty)
		}
		entries, err := hintregistry.ListEffectiveWithCatalog(trusted)
		testutil.FailErr(t, "trusted catalog after untrusted rejection", err)
		assertStockFamilyEntriesPresent(t, entries)
	})

	t.Run("trusted then untrusted winning source provenance", func(t *testing.T) {
		trusted := cloneCatalogForTest(t)
		onDisk := makeOnDiskWinnerSamePathString(t)
		if hintregistry.EffectivePolicyKey(trusted) == hintregistry.EffectivePolicyKey(onDisk) {
			t.Fatal("EffectivePolicyKey collided despite different winning Source.IsBundled()")
		}
		entries, err := hintregistry.ListEffectiveWithCatalog(trusted)
		testutil.FailErr(t, "warm trusted catalog", err)
		assertStockFamilyEntriesPresent(t, entries)
		if _, err := hintregistry.ListEffectiveWithCatalog(onDisk); !errors.Is(err, hintregistry.ErrNonStockHostProperty) {
			t.Fatalf("on-disk winning source error = %v, want %v", err, hintregistry.ErrNonStockHostProperty)
		}
	})

	t.Run("untrusted then trusted winning source provenance", func(t *testing.T) {
		onDisk := makeOnDiskWinnerSamePathString(t)
		trusted := cloneCatalogForTest(t)
		if _, err := hintregistry.ListEffectiveWithCatalog(onDisk); !errors.Is(err, hintregistry.ErrNonStockHostProperty) {
			t.Fatalf("on-disk winning source error = %v, want %v", err, hintregistry.ErrNonStockHostProperty)
		}
		entries, err := hintregistry.ListEffectiveWithCatalog(trusted)
		testutil.FailErr(t, "trusted catalog after on-disk rejection", err)
		assertStockFamilyEntriesPresent(t, entries)
	})
}

func TestEffectivePolicyKeyTracksNextStepsRevisions(t *testing.T) {
	code := policycode.SandboxBoundaryRefused.String()
	nextStepsID := extpacks.NextStepsUnitID(code)

	withSteps := func(t *testing.T, body []byte) *extpacks.EffectiveCatalog {
		t.Helper()
		cat := cloneCatalogForTest(t)
		if body == nil {
			delete(cat.Loaded, nextStepsID)
			if u, ok := cat.Units[nextStepsID]; ok {
				u.Status = extpacks.UnitStatusDisabled
				cat.Units[nextStepsID] = u
			}
			return cat
		}
		u := extpacks.UnitEffective{
			ID:           nextStepsID,
			Kind:         extpacks.NextStepsKindRoot,
			Status:       extpacks.UnitStatusLoaded,
			WinnerPackID: "acme/steps",
			Content:      body,
			Contributions: []extpacks.UnitContribution{{
				PackID:  "acme/steps",
				Path:    extpacks.OnDisk("/tmp/acme/host/next-steps/" + code + ".yaml"),
				Content: body,
			}},
		}
		cat.Units[nextStepsID] = u
		cat.Loaded[nextStepsID] = u
		return cat
	}

	stepV1 := []byte("next_steps:\n  - label: step-v1\n")
	stepV2 := []byte("next_steps:\n  - label: step-v2\n")

	catV1 := withSteps(t, stepV1)
	catV2 := withSteps(t, stepV2)
	catRemoved := withSteps(t, nil)

	if hintregistry.EffectivePolicyKey(catV1) == hintregistry.EffectivePolicyKey(catV2) {
		t.Fatal("EffectivePolicyKey did not change after next-steps content revision")
	}
	if hintregistry.EffectivePolicyKey(catV1) == hintregistry.EffectivePolicyKey(catRemoved) {
		t.Fatal("EffectivePolicyKey did not change after next-steps removal")
	}

	// Warm cache with v1, then verify changed and removed next-steps are observed.
	entriesV1, err := hintregistry.ListEffectiveWithCatalog(catV1)
	testutil.FailErr(t, "list v1", err)
	e1, ok := entryByCode(entriesV1, code)
	if !ok || !bytes.Equal(e1.NextSteps, stepV1) {
		t.Fatalf("v1 NextSteps = %q (found=%v), want %q", e1.NextSteps, ok, stepV1)
	}

	entriesV2, err := hintregistry.ListEffectiveWithCatalog(catV2)
	testutil.FailErr(t, "list v2", err)
	e2, ok := entryByCode(entriesV2, code)
	if !ok || !bytes.Equal(e2.NextSteps, stepV2) {
		t.Fatalf("v2 NextSteps = %q (found=%v), want %q", e2.NextSteps, ok, stepV2)
	}

	entriesRemoved, err := hintregistry.ListEffectiveWithCatalog(catRemoved)
	testutil.FailErr(t, "list removed", err)
	eRemoved, ok := entryByCode(entriesRemoved, code)
	if !ok || len(eRemoved.NextSteps) != 0 {
		t.Fatalf("removed NextSteps = %q (found=%v), want empty", eRemoved.NextSteps, ok)
	}
}

func TestReturnedPropertiesAndEntriesAreImmutableToCallerMutation(t *testing.T) {
	cat := cloneCatalogForTest(t)
	withActiveCatalog(t, cat)

	doom := policycode.DoomLoopRepeat.String()

	// Warm both caches, then mutate returned Entry slice elements (cold and warm).
	for pass := range 2 {
		entries, err := hintregistry.ListEffectiveWithCatalog(cat)
		testutil.FailErr(t, "list effective", err)
		found := false
		for i := range entries {
			if entries[i].Code != doom {
				continue
			}
			found = true
			if len(entries[i].Properties.Families) == 0 {
				t.Fatalf("pass %d: %s missing families", pass, doom)
			}
			entries[i].Properties.Families[0] = hintregistry.FamilySandboxPostInvoke
			if len(entries[i].Body) > 0 {
				entries[i].Body[0] = 'X'
			}
		}
		if !found {
			t.Fatalf("pass %d: %s not found in entries", pass, doom)
		}
	}

	// Mutate returned PropertiesOf and CodesIn slices.
	props := hintregistry.PropertiesOf(doom)
	if len(props.Families) == 0 {
		t.Fatalf("%s PropertiesOf missing families", doom)
	}
	props.Families[0] = hintregistry.FamilySandboxPostInvoke

	peerCodes := hintregistry.CodesIn(hintregistry.FamilyPeerShared)
	if len(peerCodes) == 0 {
		t.Fatal("CodesIn(FamilyPeerShared) empty")
	}
	peerCodes[0] = "MUTATED_CODE"

	// Verify cached classifications remain untouched.
	if hintregistry.InFamily(doom, hintregistry.FamilySandboxPostInvoke) {
		t.Fatal("caller mutation leaked FamilySandboxPostInvoke into cached Properties")
	}
	if !hintregistry.InFamily(doom, hintregistry.FamilyPeerShared) || !hintregistry.InFamily(doom, hintregistry.FamilyRepeatedCall) {
		t.Fatal("caller mutation corrupted cached DOOM_LOOP_REPEAT families")
	}
	if !slices.Equal(hintregistry.CodesIn(hintregistry.FamilySandboxPostInvoke), expectedSandboxPostInvokeCodes()) {
		t.Fatalf("FamilySandboxPostInvoke changed after caller mutation: %v", hintregistry.CodesIn(hintregistry.FamilySandboxPostInvoke))
	}
	if !slices.Equal(hintregistry.CodesIn(hintregistry.FamilyPeerShared), expectedPeerSharedCodes()) {
		t.Fatalf("FamilyPeerShared changed after caller mutation: %v", hintregistry.CodesIn(hintregistry.FamilyPeerShared))
	}
}
