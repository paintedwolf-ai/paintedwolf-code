package command

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"mvdan.cc/sh/v3/syntax"
)

func TestStaticFeedbackWordAndAnnotateOtherResolvingReferences(t *testing.T) {
	t.Parallel()

	const ref = "{{paintedwolf-secret:01234567-89ab-4cde-8f01-23456789abcd}}"

	// staticFeedbackWord edge cases.
	if _, ok := staticFeedbackWord(nil); ok {
		t.Fatal("nil word must not be static")
	}
	parseFirstWord := func(src string) *syntax.Word {
		f, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(src), "")
		testutil.FailErr(t, "parse "+src, err)
		return f.Stmts[0].Cmd.(*syntax.CallExpr).Args[0]
	}
	if got, ok := staticFeedbackWord(parseFirstWord(`'single'`)); !ok || got != "single" {
		t.Fatalf("single quoted = (%q, %v)", got, ok)
	}
	if got, ok := staticFeedbackWord(parseFirstWord(`"double"`)); !ok || got != "double" {
		t.Fatalf("double quoted = (%q, %v)", got, ok)
	}
	if _, ok := staticFeedbackWord(parseFirstWord(`"dyn-$X"`)); ok {
		t.Fatal("double quoted with expansion must not be static")
	}
	if _, ok := staticFeedbackWord(parseFirstWord(`$(echo hi)`)); ok {
		t.Fatal("command substitution must not be static")
	}

	catalog := map[string]toolcontract.CommandSpecification{
		"curl": {
			Name: "curl",
			Forms: []toolcontract.OptionForm{
				{Spellings: []string{"-H"}, Arity: 1, ValueRole: "header"},
			},
		},
		"edit": {
			Name: "edit",
			Forms: []toolcontract.OptionForm{
				{Spellings: []string{"--new-string"}, Arity: 1},
			},
		},
		"replace-lines": {
			Name: "replace-lines",
			Forms: []toolcontract.OptionForm{
				{Spellings: []string{"--content"}, Arity: 1},
			},
		},
		"jq-edit": {
			Name: "jq-edit",
			Forms: []toolcontract.OptionForm{
				{Spellings: []string{"--arg"}, Arity: 1},
			},
		},
	}

	cases := []struct {
		name     string
		source   string
		span     toolcontract.SourceSpan
		wantMark bool
	}{
		{
			name:     "external_prefix_assignment_outside_refused_span",
			source:   "echo " + ref + "\nTOKEN='" + ref + "' ./run",
			span:     toolcontract.SourceSpan{StartByte: 0, EndByte: len("echo " + ref)},
			wantMark: true,
		},
		{
			name:     "catalog_curl_header_outside_refused_span",
			source:   "echo " + ref + "\ncurl -H 'Authorization: Bearer " + ref + "'",
			span:     toolcontract.SourceSpan{StartByte: 0, EndByte: len("echo " + ref)},
			wantMark: true,
		},
		{
			name:     "catalog_edit_new_string",
			source:   "echo " + ref + "\nedit --new-string '" + ref + "'",
			span:     toolcontract.SourceSpan{StartByte: 0, EndByte: len("echo " + ref)},
			wantMark: true,
		},
		{
			name:     "catalog_replace_lines_content",
			source:   "echo " + ref + "\nreplace-lines --content '" + ref + "'",
			span:     toolcontract.SourceSpan{StartByte: 0, EndByte: len("echo " + ref)},
			wantMark: true,
		},
		{
			name:     "catalog_jq_edit_arg",
			source:   "echo " + ref + "\njq-edit --arg '" + ref + "'",
			span:     toolcontract.SourceSpan{StartByte: 0, EndByte: len("echo " + ref)},
			wantMark: true,
		},
		{
			name:     "only_refused_span_no_other_call",
			source:   "echo " + ref,
			span:     toolcontract.SourceSpan{StartByte: 0, EndByte: len("echo " + ref)},
			wantMark: false,
		},
		{
			name:     "dynamic_arg_not_proven_static",
			source:   "echo " + ref + "\ncurl -H \"Bearer $X\"",
			span:     toolcontract.SourceSpan{StartByte: 0, EndByte: len("echo " + ref)},
			wantMark: false,
		},
		{
			name:     "unparseable_source",
			source:   "if then fi (",
			span:     toolcontract.SourceSpan{},
			wantMark: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reject := &toolrejection.ToolReject{Code: "SECRET_REFERENCE_OUTSIDE_SINK"}
			annotateOtherResolvingReferences(reject, tc.source, tc.span, catalog)
			got, _ := reject.Data["secret_other_references_resolve"].(bool)
			if got != tc.wantMark {
				t.Fatalf("secret_other_references_resolve = %v, want %v", got, tc.wantMark)
			}
		})
	}

	// Early-return guards.
	already := &toolrejection.ToolReject{
		Code: "SECRET_REFERENCE_OUTSIDE_SINK",
		Data: map[string]any{"secret_other_references_resolve": true},
	}
	annotateOtherResolvingReferences(already, "echo hi", toolcontract.SourceSpan{}, catalog)
	other := &toolrejection.ToolReject{Code: "OTHER_CODE"}
	annotateOtherResolvingReferences(other, "echo "+ref, toolcontract.SourceSpan{}, catalog)
}

func TestAnnotateLiveSecretVariables(t *testing.T) {
	// Nil guards & non-matching code.
	annotateLiveSecretVariables(t.Context(), nil, nil)
	nonSecret := &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID"}
	annotateLiveSecretVariables(t.Context(), nonSecret, &programRun{})

	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "live-chat", testdbseed.DefaultProjectID)
	values := credentialstoretest.Open(t, credentialstore.Slot{
		Path:      filepath.Join(t.TempDir(), credentialstore.VaultBasename),
		Namespace: credentialstore.NamespaceManagedSecrets,
		Context:   "test managed secret",
	}, func(id string) bool { _, err := uuid.Parse(id); return err == nil })
	svc := secretcap.NewWithStore(database, values, nil)
	_, err := svc.Generate(t.Context(), secretcap.GenerateRequest{
		ProjectID: testdbseed.DefaultProjectID, ChatSessionID: "live-chat", SessionID: "live-chat",
		OperationID: "live-op-1", Name: "Grafana Pass", Variable: "GRAFANA_PASS", Purpose: "test",
	})
	testutil.FailErr(t, "generate secret", err)

	secrets := &toolexecution.Secrets{}
	secrets.SetSecretResolver(svc)
	run := &programRun{
		executor: &toolexecution.Executor{
			Secrets: secrets,
		},
		tc: tools.ToolContext{
			Identity: tools.InvocationIdentity{
				ProjectID: testdbseed.DefaultProjectID,
				SessionID: "live-chat",
			},
		},
	}
	reject := &toolrejection.ToolReject{Code: "SECRET_VARIABLE_UNSET"}
	annotateLiveSecretVariables(t.Context(), reject, run)
	names, ok := reject.Data["secret_variables"].([]string)
	if !ok || len(names) != 1 || names[0] != "GRAFANA_PASS" {
		t.Fatalf("secret_variables = %#v, want [GRAFANA_PASS]", reject.Data["secret_variables"])
	}
}
