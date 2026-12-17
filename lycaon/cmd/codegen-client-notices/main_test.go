package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/clientnotice"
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

func TestRenderTypeScriptListsExactlyTheConnectivityNotices(t *testing.T) {
	cat := &clientnotice.Catalog{Notices: []clientnotice.Notice{
		{Kind: "fetch_failure", Scope: clientnotice.ScopeApp, Title: "Title", Message: "Message.", Connectivity: true},
		{Kind: "offline", Scope: clientnotice.ScopeApp, Title: "Title", Message: "Message.", Connectivity: true},
		{Kind: "update_available", Scope: clientnotice.ScopeApp, Title: "Title", Message: "Message."},
	}}

	_, rest, found := strings.Cut(renderTypeScript(cat), "export const CONNECTIVITY_NOTICE_KINDS")
	set, _, closed := strings.Cut(rest, "]);")
	if !found || !closed {
		t.Fatalf("connectivity notice set is missing:\n%s", renderTypeScript(cat))
	}
	for _, n := range cat.Notices {
		if listed := strings.Contains(set, fmt.Sprintf("%q,", n.Kind)); listed != n.Connectivity {
			t.Fatalf("%s listed = %t, declared connectivity = %t:\n%s", n.Kind, listed, n.Connectivity, set)
		}
	}
}
