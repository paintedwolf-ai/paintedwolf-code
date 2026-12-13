package profiles

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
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

func TestWritePDFReportsReadOnlyAndPythonOnlyRendering(t *testing.T) {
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
	tpl, err := pongoplain.Compile(authoring.Body)
	testutil.FailErr(t, "compile write-pdf-reports body", err)

	// Bundled-Python without external_exec must NOT imply a host CLI is available,
	// and must state write authority vs read-only inspection truthfully.
	readOnlyEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "read-only command effects", err)
	pyOnlyReader := makeProfileReader(t, eff, "python-only", []string{"command"}, readOnlyEffects, true)
	pyOnlyVars, err := prompts.SkillVars(pyOnlyReader)
	testutil.FailErr(t, "SkillVars python-only", err)
	pyOnlyRendered, err := pongoplain.Execute(context.Background(), tpl, pyOnlyVars)
	testutil.FailErr(t, "render write-pdf-reports python-only", err)
	if strings.Contains(pyOnlyRendered, "WeasyPrint") || strings.Contains(pyOnlyRendered, "CLI") {
		t.Fatalf("python-only rendered body must not imply a host CLI is available:\n%s", pyOnlyRendered)
	}
	if !strings.Contains(pyOnlyRendered, "write authority governs") || !strings.Contains(pyOnlyRendered, "read-only inspection") {
		t.Fatalf("python-only rendered body missing conditional write-authority guidance:\n%s", pyOnlyRendered)
	}

	// Read-only mixed profile (command + bundled Python) distinguishes inspection from publishing.
	roReader := makeProfileReader(t, eff, "readonly-python", []string{"command"}, readOnlyEffects, true)
	roVars, err := prompts.SkillVars(roReader)
	testutil.FailErr(t, "SkillVars readonly", err)
	roRendered, err := pongoplain.Execute(context.Background(), tpl, roVars)
	testutil.FailErr(t, "render write-pdf-reports readonly", err)
	if !strings.Contains(roRendered, "inspect existing PDFs") || !strings.Contains(roRendered, "without claiming authority to publish") {
		t.Fatalf("read-only rendered body did not distinguish inspection from publishing:\n%s", roRendered)
	}

	// Combined profile (command with external_exec + bundled Python) exposes the conditional HTML/CSS CLI route
	// while still stating write authority.
	rwReader := makeProfileReader(t, eff, "rw-python", []string{"command"}, toolcontract.AllCommandEffects(), true)
	rwVars, err := prompts.SkillVars(rwReader)
	testutil.FailErr(t, "SkillVars readwrite", err)
	rwRendered, err := pongoplain.Execute(context.Background(), tpl, rwVars)
	testutil.FailErr(t, "render write-pdf-reports readwrite", err)
	if !strings.Contains(rwRendered, "WeasyPrint CLI") {
		t.Fatalf("combined command+bundled-python rendered body missing WeasyPrint CLI route:\n%s", rwRendered)
	}
	if !strings.Contains(rwRendered, "write authority governs") {
		t.Fatalf("combined rendered body missing write-authority boundary:\n%s", rwRendered)
	}
}

func TestPDF01PromptBudgetDeltas(t *testing.T) {
	t.Parallel()

	const (
		basePythonDesc       = "Run scripts and process data with bundled Python. Includes the standard library and fixed packages. No subprocesses."
		baseConvertDocsEntry = "- `convert-documents`: Convert Markdown, HTML, DOCX, rst, LaTeX, or PDF outputs with pandoc."
	)

	// Standalone python.yaml schema must be retired under PC01.
	if _, err := config.Read(config.ToolSchemasDir.Join("python.yaml")); err == nil {
		t.Fatal("standalone python.yaml schema must not exist after PC01")
	}
	rawCmd, err := config.Read(config.ToolSchemasDir.Join("command.yaml"))
	testutil.FailErr(t, "read command.yaml", err)
	pyEntry, err := toolschema.ParseEntry("command", rawCmd)
	testutil.FailErr(t, "parse command.yaml", err)

	eff := stockCatalogForPDFTest(t)
	bundled := loadBundledPDFSkills(t, eff)
	byName := map[string]skills.Skill{}
	for _, sk := range bundled {
		byName[sk.Name] = sk
	}
	writePDF := byName["write-pdf-reports"]
	convertDocs := byName["convert-documents"]
	afterWriteEntry := "- `" + writePDF.Name + "`: " + writePDF.Description
	afterConvertEntry := "- `" + convertDocs.Name + "`: " + convertDocs.Description

	o200k, err := tokenest.NewCounter("o200k_base")
	testutil.FailErr(t, "o200k_base counter", err)
	cl100k, err := tokenest.NewCounter("cl100k_base")
	testutil.FailErr(t, "cl100k_base counter", err)

	count := func(c tokenest.Counter, s string) int {
		if s == "" {
			return 0
		}
		n, cErr := c.Count(s)
		testutil.FailErr(t, "count tokens", cErr)
		return n
	}

	// 1. Provider-visible command schema base description stays compact.
	pyBeforeO := count(o200k, basePythonDesc)
	pyAfterO := count(o200k, pyEntry.Description)
	pyDeltaO := pyAfterO - pyBeforeO
	pyBeforeC := count(cl100k, basePythonDesc)
	pyAfterC := count(cl100k, pyEntry.Description)
	if pyAfterO > pyBeforeO+2 {
		t.Fatalf("command schema base description o200k_base = %d (delta=%d vs baseline %d)",
			pyAfterO, pyDeltaO, pyBeforeO)
	}

	// 2. Profile standing-prompt deltas (fixed instructions = 0, auto-included bodies = 0 like-for-like).
	type profileSpec struct {
		name              string
		beforeSchema      string
		afterSchema       string
		beforeListing     string
		afterListing      string
		conversionOnly    bool
		newlyEligibleAuth bool
	}
	profiles := []profileSpec{
		{
			name:              "python-only",
			beforeSchema:      basePythonDesc,
			afterSchema:       pyEntry.Description,
			beforeListing:     "",
			afterListing:      afterWriteEntry,
			newlyEligibleAuth: true,
		},
		{
			name:           "pandoc-only",
			beforeListing:  baseConvertDocsEntry,
			afterListing:   afterConvertEntry,
			conversionOnly: true,
		},
		{
			name:          "weasyprint-only",
			beforeListing: "",
			afterListing:  afterConvertEntry,
		},
		{
			name:           "both-converters",
			beforeListing:  baseConvertDocsEntry,
			afterListing:   afterConvertEntry,
			conversionOnly: true,
		},
		{
			name:              "combined-python-command-both-converters",
			beforeSchema:      basePythonDesc,
			afterSchema:       pyEntry.Description,
			beforeListing:     baseConvertDocsEntry,
			afterListing:      afterConvertEntry + "\n" + afterWriteEntry,
			newlyEligibleAuth: true,
		},
		{
			name:              "combined-python-command-no-converters",
			beforeSchema:      basePythonDesc,
			afterSchema:       pyEntry.Description,
			beforeListing:     "",
			afterListing:      afterWriteEntry,
			newlyEligibleAuth: true,
		},
		{
			name:              "read-only-python-command-no-converters",
			beforeSchema:      basePythonDesc,
			afterSchema:       pyEntry.Description,
			beforeListing:     "",
			afterListing:      afterWriteEntry,
			newlyEligibleAuth: true,
		},
		{
			name:          "neither-or-all-denied",
			beforeListing: "",
			afterListing:  "",
		},
	}

	for _, p := range profiles {
		schemaDeltaO := count(o200k, p.afterSchema) - count(o200k, p.beforeSchema)
		listingDeltaO := count(o200k, p.afterListing) - count(o200k, p.beforeListing)
		totalDeltaO := schemaDeltaO + listingDeltaO
		schemaDeltaC := count(cl100k, p.afterSchema) - count(cl100k, p.beforeSchema)
		listingDeltaC := count(cl100k, p.afterListing) - count(cl100k, p.beforeListing)
		totalDeltaC := schemaDeltaC + listingDeltaC

		t.Logf("BUDGET profile=%s o200k(schema=%+d listing=%+d total=%+d) cl100k(schema=%+d listing=%+d total=%+d)",
			p.name, schemaDeltaO, listingDeltaO, totalDeltaO, schemaDeltaC, listingDeltaC, totalDeltaC)

		if p.conversionOnly && totalDeltaO > 5 {
			t.Errorf("conversion-only profile %s exceeded +5 token budget: delta=%+d", p.name, totalDeltaO)
		}
		if p.newlyEligibleAuth && listingDeltaO > 20 {
			t.Errorf("authoring profile %s listing delta too large: %+d", p.name, listingDeltaO)
		}
	}

	// 3. Separately requested on-demand skill bodies, references, and targeted Python help.
	refBytes, err := writePDF.ReadResource("references/pdf-reports.md")
	testutil.FailErr(t, "read references/pdf-reports.md", err)
	m := pythoncatalog.ImageManifest{
		Distributions: []pythoncatalog.DistributionRecord{
			{Name: "fpdf2", NormalizedName: "fpdf2", Version: "2.9.0", Public: true, Imports: []string{"fpdf"}},
			{Name: "pypdf", NormalizedName: "pypdf", Version: "5.1.0", Public: true, Imports: []string{"pypdf"}},
		},
	}
	helpReport := pythoncatalog.RenderTargetedHelp(m, "make a PDF report", false)
	helpMerge := pythoncatalog.RenderTargetedHelp(m, "merge PDF", false)

	t.Logf("ONDEMAND python_schema(o200k=%d->%d cl100k=%d->%d) write_pdf_body(o200k=%d cl100k=%d) pdf_reports_ref(o200k=%d cl100k=%d) convert_docs_body(o200k=%d cl100k=%d) help_pdf_report(o200k=%d cl100k=%d) help_merge_pdf(o200k=%d cl100k=%d)",
		pyBeforeO, pyAfterO, pyBeforeC, pyAfterC,
		count(o200k, writePDF.Body), count(cl100k, writePDF.Body),
		count(o200k, string(refBytes)), count(cl100k, string(refBytes)),
		count(o200k, convertDocs.Body), count(cl100k, convertDocs.Body),
		count(o200k, helpReport), count(cl100k, helpReport),
		count(o200k, helpMerge), count(cl100k, helpMerge),
	)
}
