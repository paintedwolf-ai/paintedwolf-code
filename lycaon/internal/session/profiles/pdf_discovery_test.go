package profiles

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolvocab"
)

func stockCatalogForPDFTest(t *testing.T) *extpacks.EffectiveCatalog {
	t.Helper()
	content, err := extpacks.DiscoverStockContent()
	testutil.FailErr(t, "DiscoverStockContent", err)
	return extpacks.Resolve(context.Background(), extpacks.ResolveInput{
		Packs:   content,
		Desired: extpacks.EmptyDesired(),
	})
}

func loadBundledPDFSkills(t *testing.T, eff *extpacks.EffectiveCatalog) []skills.Skill {
	t.Helper()
	loaded, _ := extpacks.LoadEffectiveSkills(eff)
	var picked []skills.Skill
	for _, sk := range loaded {
		if sk.Name == "write-pdf-reports" || sk.Name == "convert-documents" {
			picked = append(picked, sk)
		}
	}
	if len(picked) != 2 {
		t.Fatalf("expected write-pdf-reports and convert-documents in bundled pack, got %d", len(picked))
	}
	return picked
}

func hostResourceState(id string, access hostresources.Access) hostresources.State {
	return hostresources.State{
		ID:          id,
		Status:      hostresources.StatusAvailable,
		HostSupport: hostresources.HostSupported,
		Access:      access,
		Surfaces:    []hostresources.ExecutionSurface{hostresources.SurfaceProcessExec},
		Connections: []hostresources.Connection{{Mode: hostresources.ConnectionNone}},
	}
}

func makeProfileReader(t *testing.T, eff *extpacks.EffectiveCatalog, id string, offered []string, cmdEffects toolcontract.CommandEffects, bundledPython bool) prompts.Reader {
	t.Helper()
	toolsMap := make(map[string]bool, len(offered))
	for _, name := range offered {
		toolsMap[name] = true
	}
	prof := sandbox.ToolProfile{
		ID:             id,
		Tools:          toolsMap,
		CommandEffects: cmdEffects,
	}
	schemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	testutil.FailErr(t, "LoadEffectiveToolSchemas", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:       []sandbox.ToolProfile{prof},
		Schemas:        schemas,
		RootCount:      1,
		PythonServices: toolcontract.PythonServices{Runtime: bundledPython},
	}, prompts.TurnProjection{
		ProfileID: id,
		Offered:   offered,
		Declared:  true,
	})
	testutil.FailErr(t, "prompts.NewReader "+id, err)
	return reader
}

type pdfSkillEligibilityCase struct {
	name               string
	offered            []string
	cmdEffects         toolcontract.CommandEffects
	bundledPython      bool
	resources          []hostresources.State
	wantWritePDF       bool
	wantConvertDocs    bool
	wantHeaderContains []string
	wantHeaderOmits    []string
	wantDeniedDiag     bool
}

func pdfSkillEligibilityCases(allCmdEffects, readOnlyEffects toolcontract.CommandEffects) []pdfSkillEligibilityCase {
	return []pdfSkillEligibilityCase{
		{
			name:            "command-with-bundled-python",
			offered:         []string{"command"},
			cmdEffects:      allCmdEffects,
			bundledPython:   true,
			wantWritePDF:    true,
			wantConvertDocs: false,
		},
		{
			name:               "pandoc-only-no-bundled-python",
			offered:            []string{"command"},
			cmdEffects:         allCmdEffects,
			bundledPython:      false,
			resources:          []hostresources.State{hostResourceState("pandoc", hostresources.AccessAllow)},
			wantWritePDF:       false,
			wantConvertDocs:    true,
			wantHeaderContains: []string{"`pandoc`"},
			wantHeaderOmits:    []string{"`weasyprint`"},
		},
		{
			name:               "weasyprint-only-no-bundled-python",
			offered:            []string{"command"},
			cmdEffects:         allCmdEffects,
			bundledPython:      false,
			resources:          []hostresources.State{hostResourceState("weasyprint", hostresources.AccessAllow)},
			wantWritePDF:       false,
			wantConvertDocs:    true,
			wantHeaderContains: []string{"`weasyprint`"},
			wantHeaderOmits:    []string{"`pandoc`"},
		},
		{
			name:          "both-converters-no-bundled-python",
			offered:       []string{"command"},
			cmdEffects:    allCmdEffects,
			bundledPython: false,
			resources: []hostresources.State{
				hostResourceState("pandoc", hostresources.AccessAllow),
				hostResourceState("weasyprint", hostresources.AccessAllow),
			},
			wantWritePDF:       false,
			wantConvertDocs:    true,
			wantHeaderContains: []string{"`pandoc`", "`weasyprint`"},
		},
		{
			name:          "combined-bundled-python-and-command-both-converters",
			offered:       []string{"command"},
			cmdEffects:    allCmdEffects,
			bundledPython: true,
			resources: []hostresources.State{
				hostResourceState("pandoc", hostresources.AccessAllow),
				hostResourceState("weasyprint", hostresources.AccessAllow),
			},
			wantWritePDF:       true,
			wantConvertDocs:    true,
			wantHeaderContains: []string{"`pandoc`", "`weasyprint`"},
		},
		{
			name:            "combined-bundled-python-and-command-no-converters",
			offered:         []string{"command"},
			cmdEffects:      allCmdEffects,
			bundledPython:   true,
			wantWritePDF:    true,
			wantConvertDocs: false,
		},
		{
			name:            "read-only-bundled-python-and-command-no-converters",
			offered:         []string{"command"},
			cmdEffects:      readOnlyEffects,
			bundledPython:   true,
			wantWritePDF:    true,
			wantConvertDocs: false,
		},
		{
			name:            "command-only-unavailable-python-neither-converter",
			offered:         []string{"command"},
			cmdEffects:      allCmdEffects,
			bundledPython:   false,
			wantWritePDF:    false,
			wantConvertDocs: false,
		},
		{
			name:            "neither-tool",
			offered:         []string{"summarize"},
			bundledPython:   true,
			wantWritePDF:    false,
			wantConvertDocs: false,
		},
		{
			name:            "weasyprint-denied-pandoc-missing",
			offered:         []string{"command"},
			cmdEffects:      allCmdEffects,
			resources:       []hostresources.State{hostResourceState("weasyprint", hostresources.AccessDeny)},
			wantWritePDF:    false,
			wantConvertDocs: false,
			wantDeniedDiag:  true,
		},
		{
			name:       "weasyprint-denied-pandoc-allowed",
			offered:    []string{"command"},
			cmdEffects: allCmdEffects,
			resources: []hostresources.State{
				hostResourceState("pandoc", hostresources.AccessAllow),
				hostResourceState("weasyprint", hostresources.AccessDeny),
			},
			wantWritePDF:       false,
			wantConvertDocs:    true,
			wantHeaderContains: []string{"`pandoc`"},
			wantHeaderOmits:    []string{"`weasyprint`"},
		},
		{
			name:       "pandoc-denied-weasyprint-allowed",
			offered:    []string{"command"},
			cmdEffects: allCmdEffects,
			resources: []hostresources.State{
				hostResourceState("pandoc", hostresources.AccessDeny),
				hostResourceState("weasyprint", hostresources.AccessAllow),
			},
			wantWritePDF:       false,
			wantConvertDocs:    true,
			wantHeaderContains: []string{"`weasyprint`"},
			wantHeaderOmits:    []string{"`pandoc`"},
		},
		{
			name:       "both-converters-denied",
			offered:    []string{"command"},
			cmdEffects: allCmdEffects,
			resources: []hostresources.State{
				hostResourceState("pandoc", hostresources.AccessDeny),
				hostResourceState("weasyprint", hostresources.AccessDeny),
			},
			wantWritePDF:    false,
			wantConvertDocs: false,
			wantDeniedDiag:  true,
		},
	}
}

func TestPDFSkillEligibilityAcrossProfilesAndHostResources(t *testing.T) {
	t.Parallel()

	eff := stockCatalogForPDFTest(t)
	bundled := loadBundledPDFSkills(t, eff)
	allCmdEffects := toolcontract.AllCommandEffects()
	readOnlyEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "read-only command effects", err)

	reachExec := hostresources.Reach{Surfaces: []hostresources.ExecutionSurface{hostresources.SurfaceProcessExec}}
	cases := pdfSkillEligibilityCases(allCmdEffects, readOnlyEffects)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			snapshot := hostresources.Snapshot{Resources: tc.resources}
			gated, diags := applySkillHostResources(context.Background(), bundled, nil, snapshot, reachExec)
			reader := makeProfileReader(t, eff, tc.name, tc.offered, tc.cmdEffects, tc.bundledPython)

			eligible := map[string]skills.Skill{}
			for _, sk := range gated {
				if toolvocab.SkillToolsOfferedForReader(sk, reader) {
					eligible[sk.Name] = sk
				}
			}

			_, gotWritePDF := eligible["write-pdf-reports"]
			_, gotConvertDocs := eligible["convert-documents"]
			if gotWritePDF != tc.wantWritePDF {
				t.Errorf("write-pdf-reports eligible = %v, want %v", gotWritePDF, tc.wantWritePDF)
			}
			if gotConvertDocs != tc.wantConvertDocs {
				t.Errorf("convert-documents eligible = %v, want %v", gotConvertDocs, tc.wantConvertDocs)
			}
			if gotConvertDocs {
				header := strings.SplitN(eligible["convert-documents"].Body, "\n\n", 2)[0]
				for _, want := range tc.wantHeaderContains {
					if !strings.Contains(header, want) {
						t.Errorf("convert-documents header missing %q:\n%s", want, header)
					}
				}
				for _, omit := range tc.wantHeaderOmits {
					if strings.Contains(header, omit) {
						t.Errorf("convert-documents header unexpectedly included %q:\n%s", omit, header)
					}
				}
			}
			if tc.wantDeniedDiag {
				foundDenied := false
				for _, d := range diags {
					if d.Code == extpacks.DiagSkillHostResourcesUnmet && strings.Contains(d.Message, "blocked by policy") {
						foundDenied = true
					}
				}
				if !foundDenied {
					t.Errorf("expected policy-blocked diagnostic, got %+v", diags)
				}
			}
		})
	}
}

func TestWritePDFReportsEligibilityAndStandaloneRetirement(t *testing.T) {
	t.Parallel()

	eff := stockCatalogForPDFTest(t)
	bundled := loadBundledPDFSkills(t, eff)
	var authoring skills.Skill
	for _, sk := range bundled {
		if sk.Name == "write-pdf-reports" {
			authoring = sk
			break
		}
	}

	readOnlyEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "read-only command effects", err)

	// 1. Standalone "python" tool is retired from catalog contracts and worker-branch protection,
	// while "command" retains worker-branch protection.
	if _, ok := toolcontract.Lookup("python"); ok {
		t.Fatal("standalone python tool must be absent from compiled tool contracts")
	}
	if tools.RequiresWorkerBranch("python") {
		t.Fatal("standalone python tool must be absent from worker-branch tools")
	}
	if !tools.RequiresWorkerBranch("command") {
		t.Fatal("command must retain worker-branch protection")
	}

	// 2. write-pdf-reports requires an eligible bundled Python stage on command:
	// unavailable Python service must hide it even when command has full effects.
	unavailReader := makeProfileReader(t, eff, "cmd-unavail", []string{"command"}, toolcontract.AllCommandEffects(), false)
	if toolvocab.SkillToolsOfferedForReader(authoring, unavailReader) {
		t.Fatal("write-pdf-reports must not be advertised when bundled Python service is unavailable")
	}

	// 3. Available bundled Python on read-only vs external_exec command surfaces
	// advertises write-pdf-reports and reflects profile_command_external_exec truthfully.
	roReader := makeProfileReader(t, eff, "cmd-ro-bundled", []string{"command"}, readOnlyEffects, true)
	if !toolvocab.SkillToolsOfferedForReader(authoring, roReader) {
		t.Fatal("write-pdf-reports should be eligible on read-only command surface with bundled Python")
	}
	if roVars, err := prompts.SkillVars(roReader); err != nil || roVars["profile_command_external_exec"] != false {
		t.Fatalf("read-only SkillVars external_exec=%v err=%v", roVars["profile_command_external_exec"], err)
	}

	rwReader := makeProfileReader(t, eff, "cmd-rw-bundled", []string{"command"}, toolcontract.AllCommandEffects(), true)
	if !toolvocab.SkillToolsOfferedForReader(authoring, rwReader) {
		t.Fatal("write-pdf-reports should be eligible on read-write command surface with bundled Python")
	}
	if rwVars, err := prompts.SkillVars(rwReader); err != nil || rwVars["profile_command_external_exec"] != true {
		t.Fatalf("read-write SkillVars external_exec=%v err=%v", rwVars["profile_command_external_exec"], err)
	}

	// 4. Actual stock write-pdf-reports must not be advertised when the projected
	// command schema lacks python_runtime="bundled".
	noSelectorReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles: []sandbox.ToolProfile{{
			ID:             "cmd-no-py-selector",
			Tools:          map[string]bool{"command": true},
			CommandEffects: toolcontract.AllCommandEffects(),
		}},
		RootCount:      1,
		PythonServices: toolcontract.PythonServices{Runtime: true},
	}, prompts.TurnProjection{
		ProfileID: "cmd-no-py-selector",
		Offered:   []string{"command"},
		ProjectedSchemas: map[string]map[string]any{
			"command": {
				"type":       "object",
				"properties": map[string]any{"command": map[string]any{"type": "string"}},
				"required":   []any{"command"},
			},
		},
		Declared: true,
	})
	testutil.FailErr(t, "noSelectorReader", err)
	if toolvocab.SkillToolsOfferedForReader(authoring, noSelectorReader) {
		t.Fatal("stock write-pdf-reports must not be advertised when command schema lacks python_runtime=bundled")
	}
}
