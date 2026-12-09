package main

import (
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
