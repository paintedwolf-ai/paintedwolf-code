package survey_test

import (
	"context"
	"fmt"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/survey"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func testScope(t *testing.T, dir string) survey.Scope {
	t.Helper()
	boundary := sandbox.NewBoundary(sandbox.Config{
		ProjectRootRequired: true,
		RejectSymlinkEscape: true,
	}, []sandbox.ToolProfile{{
		ID:    toolprofiles.DefaultToolProfileID,
		Tools: map[string]bool{"grep": true, "find": true, "list_dir": true},
	}})
	return survey.Scope{
		Boundary: boundary,
		ToolCtx: tools.ToolContext{
			Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}},
				ActiveRootID: "r1"},
			Identity: tools.InvocationIdentity{Agent: toolprofiles.DefaultToolProfileID},
		},
	}
}

func writeFixtureRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"main.go":              "package main\nfunc main() { _ = os.Getenv(\"HOME\") }\n",
		"internal/store.go":    "package internal\n// store\n",
		"internal/api.go":      "package internal\n// GET /v1/health\n",
		"pkg/routes/routes.go": "package routes\n// HandleFunc(\"/v1/foo\")\n",
	}
	for rel, body := range files {
		abs := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			testutil.FailErr(t, "mkdir", err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			testutil.FailErr(t, "write", err)
		}
	}
	return dir
}

func TestRunnerFixtureRepo(t *testing.T) {
	dir := writeFixtureRepo(t)
	cat := &survey.Catalog{Bundles: map[string]survey.Bundle{
		"ssot_drift": {
			ID: "ssot_drift",
			Probes: []survey.Probe{
				{Kind: survey.ProbeGrep, Pattern: "Getenv", Path: ".", Label: "env_reads", Priority: 10},
				{Kind: survey.ProbeGrep, Pattern: "/v1/", Path: ".", Label: "routes", Priority: 5},
			},
		},
	}}
	runner := survey.NewRunner(cat, survey.DefaultCaps())
	result, err := runner.Run(context.Background(), "ssot_drift", ".", testScope(t, dir))
	testutil.FailErr(t, "Run", err)
	if result.ProbesRun != 2 {
		t.Fatalf("probes_run = %d want 2", result.ProbesRun)
	}
	if len(result.Ledger.Handles) == 0 {
		t.Fatal("expected candidate records")
	}
	if result.Digest == "" {
		t.Fatal("expected digest")
	}
	for _, rec := range result.Ledger.Handles {
		if !rec.Survey {
			t.Fatalf("record %q not survey-grade", rec.Handle)
		}
	}
}

func TestRunnerResolveEvidence(t *testing.T) {
	dir := writeFixtureRepo(t)
	cat := &survey.Catalog{Bundles: map[string]survey.Bundle{
		"t": {
			ID: "t",
			Probes: []survey.Probe{{
				Kind: survey.ProbeGrep, Pattern: "Getenv", Path: ".", Label: "env", Priority: 1,
			}},
		},
	}}
	result, err := survey.NewRunner(cat, survey.DefaultCaps()).Run(context.Background(), "t", ".", testScope(t, dir))
	testutil.FailErr(t, "Run", err)
	var targetRec evidence.Record
	for _, rec := range result.Ledger.Handles {
		if rec.Path != "" {
			targetRec = rec
			break
		}
	}
	if targetRec.Path == "" {
		t.Fatal("no path in ledger")
	}
	if len(targetRec.LineRanges) == 0 {
		t.Fatalf("record %q has no delivered line ranges", targetRec.Handle)
	}
	res := evidence.Resolve(evidence.CitationRoots{ProjectDir: dir}, evidence.Triple{
		Path:    targetRec.Path,
		Line:    targetRec.LineRanges[0].Start,
		Excerpt: `os.Getenv("HOME")`,
	}, result.Ledger, "")
	if res.Verdict == evidence.VerdictUnverifiable {
		t.Fatalf("resolve verdict = %q", res.Verdict)
	}
}

func TestRunnerPathEscape(t *testing.T) {
	dir := writeFixtureRepo(t)
	cat := &survey.Catalog{Bundles: map[string]survey.Bundle{
		"t": {ID: "t", Probes: []survey.Probe{{Kind: survey.ProbeGrep, Pattern: "x", Label: "p", Priority: 1}}},
	}}
	_, err := survey.NewRunner(cat, survey.DefaultCaps()).Run(context.Background(), "t", "../outside", testScope(t, dir))
	if err == nil {
		t.Fatal("expected path escape error")
	}
}

func TestRunnerProbeBatchBoundPreservesEveryProbe(t *testing.T) {
	dir := writeFixtureRepo(t)
	probes := []survey.Probe{
		{Kind: survey.ProbeGrep, Pattern: "Getenv", Label: "high", Priority: 10},
		{Kind: survey.ProbeGrep, Pattern: "/v1/", Label: "low", Priority: 1},
	}
	cat := &survey.Catalog{Bundles: map[string]survey.Bundle{
		"t": {ID: "t", Probes: probes},
	}}
	caps := survey.DefaultCaps()
	caps.MaxProbeBatch = 1
	result, err := survey.NewRunner(cat, caps).Run(context.Background(), "t", ".", testScope(t, dir))
	testutil.FailErr(t, "Run", err)
	if result.ProbesRun != 2 {
		t.Fatalf("probes_run = %d want 2", result.ProbesRun)
	}
	if len(result.ProbeSummaries) != 2 {
		t.Fatalf("probe summaries = %+v, want 2", result.ProbeSummaries)
	}
	if high := result.ProbeSummaries[0]; high.Label != "high" || high.Err != "" || high.MatchCount == 0 || high.Emitted == 0 {
		t.Fatalf("high probe summary = %+v, want non-empty match without error", high)
	}
	if low := result.ProbeSummaries[1]; low.Label != "low" || low.Err != "" || low.MatchCount == 0 || low.Emitted == 0 {
		t.Fatalf("low probe summary = %+v, want non-empty match without error", low)
	}
	paths := map[string]bool{}
	for _, rec := range result.Ledger.Handles {
		paths[rec.Path] = true
	}
	for _, want := range []string{"main.go", "internal/api.go", "pkg/routes/routes.go"} {
		if !paths[want] {
			t.Fatalf("delivered ledger paths = %v, missing %q", paths, want)
		}
	}
}

func TestRunnerBatchProbeFailureIsolation(t *testing.T) {
	dir := writeFixtureRepo(t)
	cat := &survey.Catalog{Bundles: map[string]survey.Bundle{
		"t": {ID: "t", Probes: []survey.Probe{
			{Kind: survey.ProbeGrep, Pattern: "Getenv", Label: "ok", Priority: 10},
			{Kind: survey.ProbeGrep, Pattern: "(?", Label: "bad", Priority: 1},
		}},
	}}
	result, err := survey.NewRunner(cat, survey.DefaultCaps()).Run(context.Background(), "t", ".", testScope(t, dir))
	testutil.FailErr(t, "Run", err)
	if result.ProbesRun != 1 {
		t.Fatalf("probes_run = %d want 1", result.ProbesRun)
	}
	if len(result.ProbeSummaries) != 2 {
		t.Fatalf("probe summaries = %+v, want 2", result.ProbeSummaries)
	}
	byLabel := map[string]survey.ProbeSummary{}
	for _, s := range result.ProbeSummaries {
		byLabel[s.Label] = s
	}
	if okSum := byLabel["ok"]; okSum.Label != "ok" || okSum.Err != "" || okSum.MatchCount == 0 || okSum.Emitted == 0 {
		t.Fatalf("ok probe summary = %+v, want clean match", okSum)
	}
	if badSum := byLabel["bad"]; badSum.Label != "bad" || badSum.Err == "" || badSum.Emitted != 0 {
		t.Fatalf("bad probe summary = %+v, want isolated error with 0 emitted", badSum)
	}
	sawMain := false
	for _, rec := range result.Ledger.Handles {
		if rec.Path == "main.go" {
			sawMain = true
		}
	}
	if !sawMain {
		t.Fatalf("surviving ok probe lost main.go record from ledger: %+v", result.Ledger.Handles)
	}
}

func TestRunnerRolledMatchesActualGrouping(t *testing.T) {
	dir := t.TempDir()
	var body strings.Builder
	body.WriteString("package routes\n")
	for i := 0; i < 10; i++ {
		body.WriteString(fmt.Sprintf("const p%d = \"/v1/item%d\"\n", i, i))
	}
	testutil.FailErr(t, "write routes", os.WriteFile(filepath.Join(dir, "routes.go"), []byte(body.String()), 0o644))

	// Total raw matches (10) exceed EmitCap (5), but kept sampled records (3) do not:
	// emitWithRollup does not group them, so Rolled must be false.
	cat := &survey.Catalog{Bundles: map[string]survey.Bundle{
		"sampled_no_rollup": {
			ID: "sampled_no_rollup",
			Probes: []survey.Probe{{
				Kind: survey.ProbeGrep, Pattern: `"/v1/`, Path: ".", Label: "routes",
				Priority: 10, EmitCap: 5,
			}},
		},
		"sampled_with_rollup": {
			ID: "sampled_with_rollup",
			Probes: []survey.Probe{{
				Kind: survey.ProbeGrep, Pattern: `"/v1/`, Path: ".", Label: "routes",
				Priority: 10, EmitCap: 2,
			}},
		},
	}}
	caps := survey.DefaultCaps()
	caps.GrepMatchCap = 3
	runner := survey.NewRunner(cat, caps)

	unrolled, err := runner.Run(context.Background(), "sampled_no_rollup", ".", testScope(t, dir))
	testutil.FailErr(t, "Run sampled_no_rollup", err)
	sum := unrolled.ProbeSummaries[0]
	if !sum.Sampled || sum.MatchCount != 10 || sum.SampleCount != 3 {
		t.Fatalf("sampled_no_rollup summary = %+v, want sampled 3 of 10", sum)
	}
	if sum.Rolled || sum.Emitted != 3 {
		t.Fatalf("sampled_no_rollup summary = %+v, want Rolled=false Emitted=3", sum)
	}
	for _, rec := range unrolled.Ledger.Handles {
		if rec.Kind == "rollup" {
			t.Fatalf("unexpected rollup record when kept records <= EmitCap: %+v", rec)
		}
	}

	rolled, err := runner.Run(context.Background(), "sampled_with_rollup", ".", testScope(t, dir))
	testutil.FailErr(t, "Run sampled_with_rollup", err)
	rolledSum := rolled.ProbeSummaries[0]
	if !rolledSum.Rolled {
		t.Fatalf("sampled_with_rollup summary = %+v, want Rolled=true", rolledSum)
	}
}

func TestRunnerEmitCapRollup(t *testing.T) {
	dir := t.TempDir()
	var body strings.Builder
	body.WriteString("package routes\n")
	for i := 0; i < 8; i++ {
		body.WriteString(`const path` + string(rune('A'+i)) + ` = "/v1/item` + string(rune('0'+i)) + "\"\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "routes.go"), []byte(body.String()), 0o644); err != nil {
		testutil.FailErr(t, "write routes", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "other.go"), []byte("package other\nconst x = \"/v1/only\"\n"), 0o644); err != nil {
		testutil.FailErr(t, "write other", err)
	}
	cat := &survey.Catalog{Bundles: map[string]survey.Bundle{
		"api_routes": {
			ID: "api_routes",
			Probes: []survey.Probe{{
				Kind: survey.ProbeGrep, Pattern: `"/v1/`, Path: ".", Label: "http_path_literals",
				Priority: 10, EmitCap: 1,
			}},
		},
	}}
	result, err := survey.NewRunner(cat, survey.DefaultCaps()).Run(context.Background(), "api_routes", ".", testScope(t, dir))
	testutil.FailErr(t, "Run", err)
	if len(result.ProbeSummaries) != 1 {
		t.Fatalf("summaries = %d", len(result.ProbeSummaries))
	}
	sum := result.ProbeSummaries[0]
	if !sum.Rolled {
		t.Fatalf("expected rolled summary: %+v", sum)
	}
	if sum.Emitted != 1 {
		t.Fatalf("emitted = %d want 1", sum.Emitted)
	}
	if len(result.Ledger.Handles) != 1 {
		t.Fatalf("ledger size = %d want 1", len(result.Ledger.Handles))
	}
	var rec evidence.Record
	for _, r := range result.Ledger.Handles {
		rec = r
		break
	}
	if rec.Kind != "rollup" {
		t.Fatalf("kind = %q want rollup", rec.Kind)
	}
	if rec.Path != "routes.go" {
		t.Fatalf("path = %q want routes.go (highest hit count)", rec.Path)
	}
	if !strings.Contains(result.Digest, "shape:") {
		t.Fatalf("digest missing shape: %s", result.Digest)
	}
	if !strings.Contains(result.Digest, "drill:") {
		t.Fatalf("digest missing drill: %s", result.Digest)
	}
}

func TestRunnerGrepCapRetainsFullScopeCount(t *testing.T) {
	dir := t.TempDir()
	for i := range 100 {
		name := filepath.Join(dir, fmt.Sprintf("file-%03d.txt", i))
		if err := os.WriteFile(name, []byte("needle\n"), 0o644); err != nil {
			testutil.FailErr(t, "write grep fixture", err)
		}
	}
	cat := &survey.Catalog{Bundles: map[string]survey.Bundle{
		"coverage": {ID: "coverage", Probes: []survey.Probe{{
			Kind: survey.ProbeGrep, Pattern: "needle", Path: ".", Label: "needle", Priority: 10,
		}}},
	}}
	caps := survey.DefaultCaps()
	caps.GrepMatchCap = 10
	result, err := survey.NewRunner(cat, caps).Run(context.Background(), "coverage", ".", testScope(t, dir))
	testutil.FailErr(t, "Run", err)
	if len(result.ProbeSummaries) != 1 {
		t.Fatalf("summaries = %#v", result.ProbeSummaries)
	}
	summary := result.ProbeSummaries[0]
	if summary.MatchCount != 100 || summary.SampleCount != 10 || !summary.Sampled || summary.FilesExamined != 100 {
		t.Fatalf("summary = %+v", summary)
	}
	if !strings.Contains(result.Digest, "full candidate pass; representative sample=10") {
		t.Fatalf("digest = %s", result.Digest)
	}
}
