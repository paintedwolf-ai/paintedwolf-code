package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/denvocabtest"
)

func TestRenderDenVocabGeneratesTypedConstantNamespaces(t *testing.T) {
	t.Parallel()
	source := []byte(`components:
  schemas:
    SourceEncoding:
      type: string
      enum: [utf-8, utf-16le-bom]
    LLMCallStatus:
      type: string
      enum: [running, completed]
    EventTopic:
      type: string
      enum: [session, watch.updated]
    CompletionReportDefectCode:
      type: string
      enum: [REPORT_FENCE_UNREADABLE]
    NonEnumObject:
      type: object
      properties:
        id: {type: string}
`)
	got, err := renderDenVocab(source)
	testutil.FailErr(t, "render Den vocab", err)
	text := string(got)

	wantSnippets := []string{
		"import type {\n  CompletionReportDefectCode,\n  EventTopic,\n  LLMCallStatus,\n  SourceEncoding,\n} from \"./types.ts\";",
		"export const COMPLETION_REPORT_DEFECT_CODE = {\n  REPORT_FENCE_UNREADABLE: \"REPORT_FENCE_UNREADABLE\",\n} as const satisfies Record<string, CompletionReportDefectCode>;",
		"export const EVENT_TOPIC = {\n  SESSION: \"session\",\n  WATCH_UPDATED: \"watch.updated\",\n} as const satisfies Record<string, EventTopic>;",
		"export const LLM_CALL_STATUS = {\n  RUNNING: \"running\",\n  COMPLETED: \"completed\",\n} as const satisfies Record<string, LLMCallStatus>;",
		"export const SOURCE_ENCODING = {\n  UTF_8: \"utf-8\",\n  UTF_16LE_BOM: \"utf-16le-bom\",\n} as const satisfies Record<string, SourceEncoding>;",
	}
	for _, want := range wantSnippets {
		if !strings.Contains(text, want) {
			t.Fatalf("missing expected snippet:\n%s\n\nin output:\n%s", want, text)
		}
	}
	if strings.Contains(text, "NonEnumObject") {
		t.Fatalf("non-enum schema should not be emitted:\n%s", text)
	}
}

func TestRenderDenVocabRejectsInvalidEnums(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		source    string
		errorText string
	}{
		{
			name:      "empty enum",
			source:    "components:\n  schemas:\n    Empty:\n      type: string\n      enum: []\n",
			errorText: "empty enum",
		},
		{
			name:      "duplicate value",
			source:    "components:\n  schemas:\n    Dup:\n      type: string\n      enum: [a, a]\n",
			errorText: "duplicate enum value",
		},
		{
			name:      "key collision",
			source:    "components:\n  schemas:\n    Collide:\n      type: string\n      enum: [foo-bar, foo_bar]\n",
			errorText: "key collision",
		},
		{
			name:      "schema name collision",
			source:    "components:\n  schemas:\n    FooBar:\n      type: string\n      enum: [a]\n    Foo_Bar:\n      type: string\n      enum: [b]\n",
			errorText: "vocab constant name collision",
		},
		{
			name:      "no enums",
			source:    "components:\n  schemas:\n    OnlyObj:\n      type: object\n",
			errorText: "no OpenAPI string enum schemas found",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := renderDenVocab([]byte(tc.source))
			if err == nil || !strings.Contains(err.Error(), tc.errorText) {
				t.Fatalf("got %v, want error containing %q", err, tc.errorText)
			}
		})
	}
}

func TestToScreamingSnake(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"SessionStatus":           "SESSION_STATUS",
		"CLIOpenAction":           "CLI_OPEN_ACTION",
		"LLMCallStatus":           "LLM_CALL_STATUS",
		"utf-8":                   "UTF_8",
		"watch.updated":           "WATCH_UPDATED",
		"REPORT_FENCE_UNREADABLE": "REPORT_FENCE_UNREADABLE",
		"2fa":                     "_2FA",
	}
	for in, want := range cases {
		if got := toScreamingSnake(in); got != want {
			t.Fatalf("toScreamingSnake(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDenVocabCoversAllBundledStringEnums(t *testing.T) {
	t.Parallel()
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	testutil.FailErr(t, "resolve repo root", err)

	openapiRaw, err := os.ReadFile(filepath.Join(repoRoot, "docs", "openapi.yaml"))
	testutil.FailErr(t, "read openapi.yaml", err)

	vocabs, err := loadDenVocabSchemas(openapiRaw)
	testutil.FailErr(t, "load Den vocab schemas", err)
	if len(vocabs) == 0 {
		t.Fatal("expected OpenAPI string enum schemas")
	}

	bySchema := make(map[string][]string, len(vocabs))
	for _, v := range vocabs {
		vals := make([]string, len(v.Members))
		for i, m := range v.Members {
			vals[i] = m.Value
		}
		bySchema[v.SchemaName] = vals
	}

	want := denvocabtest.StringEnums(t, openapiRaw)
	for name, values := range want {
		if !reflect.DeepEqual(bySchema[name], values) {
			t.Errorf("Den schema %s members = %v, want %v", name, bySchema[name], values)
		}
	}
	for name := range bySchema {
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected Den schema %s", name)
		}
	}
}
