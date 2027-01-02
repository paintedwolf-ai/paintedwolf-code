package contract

import (
	"bytes"
	"context"
	"encoding/base64"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// Every evidence source emits card-ready matches with a non-empty GenericShape
// that compile into a valid secret approval card.
func assertEveryMatchCarriesAGenericShape(t *testing.T, _ string) {
	t.Helper()
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "secretmatch.BuildMatcher", err)
	fingerprinter, err := secretmatch.NewFingerprinter([]byte(strings.Repeat("k", 32)))
	testutil.FailErr(t, "secretmatch.NewFingerprinter", err)
	matcher.SetFingerprinter(fingerprinter)

	const (
		catalogSecret   = "AKIAQYJK5TXV4NZR7SGB"
		harvestedSecret = "orchard-protected-value-7731"
	)
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{
			Name:           "TEST_TOKEN",
			Container:      ".env",
			Secret:         harvestedSecret,
			RuleID:         secretmatch.ManagedRuleID,
			Title:          secretmatch.ManagedRuleTitle,
			Fingerprint:    "sf1_0123456789abcdef",
			Reference:      "pwref:v1:01234567-89ab-4cde-8f01-23456789abcd",
			NonDisclosable: true,
		}}
	})

	checkMatches := func(source string, matches []secretmatch.Match) {
		t.Helper()
		if len(matches) == 0 {
			t.Fatalf("%s produced 0 matches for planted secret", source)
		}
		for _, match := range matches {
			if strings.TrimSpace(match.GenericShape) == "" {
				t.Fatalf("%s produced match %q with empty GenericShape", source, match.RuleID)
			}
			screen := &hitl.SecretScreen{
				Surface: string(secretmatch.SurfaceHTTPRequest), SurfaceLabel: "HTTP request",
				CanRedact: true, CanTrack: true,
				DestinationID: "https://api.example.com", DestinationLabel: "api.example.com",
				DestinationKind: secretmatch.DestinationService,
				RuleID:          match.RuleID, RuleTitle: match.Title,
				GenericShape: match.GenericShape, Occurrences: 1,
				SourceKind: "tool_argument", SourcePath: "body", OriginKind: secretmatch.OriginField,
			}
			action := hitl.ProposedAction{
				Invocation:   hitl.ActionInvocation{Tool: "command"},
				Presentation: hitl.ActionPresentation{Command: "curl https://api.example.com"},
				Scope:        hitl.ActionScope{SessionID: "chat-1", RootSessionID: "chat-1", ProjectID: "proj", ProjectDir: "/tmp/proj"},
			}
			decision := &gate.Decision{
				Primary: api.GateSecretOutbound, Posture: gate.PostureBalanced,
				Cited: []gate.Fact{{Gate: api.GateSecretOutbound, Key: "secret.rule", Value: match.Title, Source: "payload_lens"}},
			}
			if _, err := hitl.CompileCheckpointApprovalPlan(hitl.CheckpointRequest{
				ProposedAction: &action, Decision: decision, Payload: screen, Title: "Fixture",
			}); err != nil {
				t.Fatalf("%s match %q (shape=%q) failed approval card compilation: %v", source, match.RuleID, match.GenericShape, err)
			}
		}
	}

	// 1. Catalog detector (secretmatch.go)
	checkMatches("catalog", matcher.Screen("key="+catalogSecret))
	// 2. Harvested needle cursor (needle_cursor.go)
	checkMatches("needle_cursor", matcher.Screen("token="+harvestedSecret))
	// 3. Managed value (managed.go)
	managedMatch, err := matcher.ManagedValue(harvestedSecret, "TEST_TOKEN", "pwref:v1:01234567-89ab-4cde-8f01-23456789abcd")
	testutil.FailErr(t, "ManagedValue", err)
	checkMatches("managed", []secretmatch.Match{managedMatch})
	// 4. OCR confusion (ocr_confusion.go)
	checkMatches("ocr_confusion", matcher.ScreenOCR("token="+harvestedSecret))
	// 5. Stream encoded echo (stream_echo.go)
	encoded := base64.StdEncoding.EncodeToString([]byte(harvestedSecret))
	var streamOut bytes.Buffer
	res, err := matcher.ScreenBytes(t.Context(), strings.NewReader("payload="+encoded), &streamOut, "stream",
		secretmatch.StreamPolicy{ManagedEchoes: true},
		secretmatch.StreamBounds{InputBytes: 1 << 20, OutputBytes: 1 << 20, MemoryBytes: 32 << 20, DetectorWork: 1 << 36},
		nil, nil, nil)
	testutil.FailErr(t, "ScreenBytes managed echo", err)
	if !res.Redacted || strings.Contains(streamOut.String(), encoded) {
		t.Fatalf("stream_echo failed to redact encoded managed secret: redacted=%v out=%q", res.Redacted, streamOut.String())
	}
}

func assertOutboundSecretMatchHasNoValue(t *testing.T, root string) {
	t.Helper()
	src := filepath.Join(root, "lycaon/internal/secretmatch/secretmatch.go")
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, src, nil, 0)
	testutil.FailErr(t, "parse secretmatch.go", err)
	var matchFields []string
	ast.Inspect(f, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Name == nil || ts.Name.Name != "Match" {
			return true
		}
		st, ok := ts.Type.(*ast.StructType)
		if !ok {
			return true
		}
		for _, field := range st.Fields.List {
			for _, name := range field.Names {
				matchFields = append(matchFields, name.Name)
			}
		}
		return false
	})
	if len(matchFields) == 0 {
		t.Fatal("secretmatch.Match struct not found")
	}
	for _, name := range matchFields {
		switch strings.ToLower(name) {
		case "secret", "match", "line", "value", "raw":
			t.Fatalf("secretmatch.Match must not retain matched value field %q", name)
		}
	}
	// Provenance fields remain value-free.
	want := map[string]bool{
		"RuleID": true, "Title": true, "Severity": true,
		"Start": true, "End": true, "GenericShape": true,
		"Fingerprint": true, "vendor": true,
		"VarName": true, "Container": true, "Source": true,
		"Reference": true, "Retired": true, "NonDisclosable": true,
	}
	for _, name := range matchFields {
		if !want[name] {
			t.Fatalf("unexpected Match field %q", name)
		}
		delete(want, name)
	}
	for missing := range want {
		t.Fatalf("Match missing field %q", missing)
	}
	dir := filepath.Join(root, "lycaon/internal/secretmatch")
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "read secretmatch", err)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		raw := contractcheck.ReadRepoFile(t, root, filepath.Join("lycaon/internal/secretmatch", e.Name()))
		if strings.Contains(raw, "type Finding struct") {
			t.Fatalf("%s must not export Finding", e.Name())
		}
		if strings.Contains(raw, "func ") && strings.Contains(raw, ") report.Finding") {
			t.Fatalf("%s must not return report.Finding", e.Name())
		}
	}
}

func assertOutboundSecretGitleaksNamespace(t *testing.T, root string) {
	t.Helper()
	sm := contractcheck.ReadRepoFile(t, root, "lycaon/internal/secretmatch/secretmatch.go")
	if !strings.Contains(sm, "gitleaks/v8/detect") {
		t.Fatal("secretmatch must import gitleaks/v8/detect")
	}
	if !strings.Contains(sm, `gitleaksPrefix = "gitleaks:"`) && !strings.Contains(sm, `"gitleaks:"`) {
		t.Fatal("secretmatch must use gitleaks: rule-id prefix")
	}
	needles := []string{"AKIA", "ghp_", "xox", "AIza", "sk-ant"}
	allowRel := func(rel string) bool {
		rel = filepath.ToSlash(rel)
		switch {
		case strings.Contains(rel, "/vendor/"),
			strings.Contains(rel, "gitleaks/"),
			strings.Contains(rel, "secret-patterns/"),
			strings.HasSuffix(rel, "/secret-placeholders.yaml"),
			strings.Contains(rel, "detection-packs/"),
			strings.Contains(rel, "/testdata/"),
			strings.HasSuffix(rel, "_test.go"),
			strings.Contains(rel, "/test/"),
			strings.Contains(rel, "/approvals/outbound_secret/"),
			strings.Contains(rel, "user-notices/outbound_secret"),
			strings.Contains(rel, "policy/OUTBOUND_SECRET_DENIED.yaml"):
			return true
		default:
			return false
		}
	}
	err := filepath.WalkDir(filepath.Join(root, "lycaon"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if name == "vendor" || name == ".git" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") && !strings.HasSuffix(d.Name(), ".yaml") {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		if allowRel(rel) {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		text := string(raw)
		for _, n := range needles {
			if strings.Contains(text, n) {
				t.Errorf("%s contains credential-shape literal %q outside allowlisted rule sources", rel, n)
			}
		}
		return nil
	})
	testutil.FailErr(t, "walk credential literals", err)
}
