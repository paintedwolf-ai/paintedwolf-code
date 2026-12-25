package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/clientnotice"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/usernotice"
)

func TestRenderTypeScriptNormalizesCatalogEntries(t *testing.T) {
	cat := &clientnotice.Catalog{Notices: []clientnotice.Notice{
		{Kind: "fetch_failure", Scope: clientnotice.ScopeApp, Title: "Fetch failed", Message: "Try again."},
		{Kind: "update_available", Scope: clientnotice.ScopeApp, Title: "Update ready", Message: "Restart.", Action: "retry_contribution_frame"},
	}}

	got := renderTypeScript(cat)
	for _, want := range []string{
		"export type ClientNoticeKind =\n  | \"fetch_failure\"\n  | \"update_available\";",
		"export const CLIENT_NOTICES: Readonly<Record<ClientNoticeKind, ClientNoticeCopy>> = {",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("generated TypeScript missing %q:\n%s", want, got)
		}
	}
	if !strings.Contains(got, "export type SidecarStartFailure = never;") {
		t.Fatalf("a catalog without start failures must emit an empty failure type:\n%s", got)
	}
	if strings.Contains(got, "satisfies Record<string") {
		t.Fatalf("generated TypeScript uses an open catalog key type:\n%s", got)
	}
}

func TestClientNoticeActionTypeIsTheDeclaredActions(t *testing.T) {
	none := &clientnotice.Catalog{Notices: []clientnotice.Notice{{Kind: "a"}}}
	if got := clientNoticeActionType(none); got != "never" {
		t.Fatalf("no actions = %s", got)
	}
	two := &clientnotice.Catalog{Notices: []clientnotice.Notice{{Kind: "a", Action: "prompt_retry"}, {Kind: "b", Action: "open_ai_providers"}, {Kind: "c", Action: "prompt_retry"}}}
	if got := clientNoticeActionType(two); got != `"open_ai_providers" | "prompt_retry"` {
		t.Fatalf("actions = %s", got)
	}
}

func TestRenderTypeScriptEmitsEveryStartFailureFact(t *testing.T) {
	cat := &clientnotice.Catalog{}
	for _, recovery := range clientnotice.StartFailureRecoveries() {
		for _, resettable := range []bool{false, true} {
			for _, show := range []bool{false, true} {
				kind := fmt.Sprintf("%s_%t_%t", recovery, resettable, show)
				cat.Notices = append(cat.Notices, clientnotice.Notice{
					Kind: kind, Scope: clientnotice.ScopeApp, Title: "Title", Message: "Message.",
					StartFailure: &clientnotice.StartFailure{Recovery: recovery, Resettable: resettable, ShowDiagnostic: show},
				})
			}
		}
	}
	cat.Notices = append(cat.Notices, clientnotice.Notice{Kind: "plain", Scope: clientnotice.ScopeApp, Title: "Title", Message: "Message."})

	got := renderTypeScript(cat)
	for _, recovery := range clientnotice.StartFailureRecoveries() {
		if !strings.Contains(got, "  | \""+string(recovery)+"\"") {
			t.Fatalf("recovery %q missing from StartFailureRecovery:\n%s", recovery, got)
		}
	}
	_, declarations, hasUnion := strings.Cut(got, "export type SidecarStartFailure")
	union, facts, hasFacts := strings.Cut(declarations, "export const START_FAILURES")
	if !hasUnion || !hasFacts {
		t.Fatalf("generated start failure declarations are incomplete:\n%s", got)
	}
	for _, n := range cat.Notices {
		named := strings.Contains(union, fmt.Sprintf("%q", n.Kind))
		if n.StartFailure == nil {
			if named || strings.Contains(facts, " "+n.Kind+":") {
				t.Fatalf("%s carries no start failure but is emitted as one:\n%s", n.Kind, got)
			}
			continue
		}
		fact := fmt.Sprintf("  %s: { recovery: %q, resettable: %t, showDiagnostic: %t },\n",
			n.Kind, n.StartFailure.Recovery, n.StartFailure.Resettable, n.StartFailure.ShowDiagnostic)
		if !named || !strings.Contains(facts, fact) {
			t.Fatalf("%s facts missing; want %q in:\n%s", n.Kind, fact, got)
		}
	}
}

func TestRenderTypeScriptCarriesConnectivityForEveryCatalogNotice(t *testing.T) {
	cat, err := clientnotice.Load()
	testutil.FailErr(t, "clientnotice.Load failed", err)
	got := renderTypeScript(cat)
	_, entries, found := strings.Cut(got, "export const CLIENT_NOTICES")
	entries, _, closed := strings.Cut(entries, "\n};\n")
	if !found || !closed {
		t.Fatalf("generated TypeScript has no notice catalog:\n%s", got)
	}
	for _, n := range cat.Notices {
		_, entry, ok := strings.Cut(entries, "\n  "+n.Kind+": {\n")
		entry, _, _ = strings.Cut(entry, "\n  },")
		if !ok {
			t.Fatalf("%s has no generated entry", n.Kind)
		}
		if carried := strings.Contains(entry, "connectivity: true,"); carried != n.Connectivity {
			t.Errorf("%s carries connectivity = %t, declares %t", n.Kind, carried, n.Connectivity)
		}
	}
}

func TestRefusalsAreNoticesAHandlerCanSay(t *testing.T) {
	placed := &usernotice.Notification{Tier: usernotice.TierNonCatastrophic, Scope: usernotice.ScopeApp}
	http := func(message string, schema usernotice.ContextSchema) usernotice.Entry {
		return usernotice.Entry{Surfaces: []string{"http"}, Notification: placed, Title: "Title", Message: message, ContextSchema: schema}
	}
	useDefaults := true
	silent := usernotice.ContextSchema{Required: []string{"kind"}}
	cfg := &usernotice.Config{UserNotices: map[string]usernotice.Entry{
		"root_busy":      http("{{ root_id }}: {{ count }}", usernotice.ContextSchema{Required: []string{"root_id"}, Optional: []string{"count"}, Kinds: map[string]usernotice.FactKind{"count": usernotice.FactInteger}}),
		"invalid_path":   http("Says nothing of its fact.", silent),
		"body_too_large": {Surfaces: []string{"http"}, Notification: placed, UseDefaults: &useDefaults},
		"not_a_code":     http("No API error has this code.", usernotice.ContextSchema{}),
	}}
	if got := usernotice.RefusalCodes(cfg); !slices.Equal(got, []string{"root_busy"}) {
		t.Fatalf("refusals = %v, want only the notice that says its facts", got)
	}
	source, err := renderRefusals(cfg)
	testutil.FailErr(t, "render refusals", err)
	file, err := parser.ParseFile(token.NewFileSet(), "refusals.go", source, 0)
	testutil.FailErr(t, "parse refusals", err)
	fields := map[string]string{}
	ast.Inspect(file, func(n ast.Node) bool {
		if spec, ok := n.(*ast.TypeSpec); ok && spec.Name.Name == "RootBusy" {
			for _, field := range spec.Type.(*ast.StructType).Fields.List {
				fields[field.Names[0].Name] = field.Type.(*ast.Ident).Name
			}
		}
		return true
	})
	if want := map[string]string{"RootID": "string", "Count": "int"}; !maps.Equal(fields, want) {
		t.Fatalf("fields = %v, want %v", fields, want)
	}
}
