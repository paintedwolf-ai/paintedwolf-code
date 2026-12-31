package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/cmd/internal/denvocab"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/denvocabtest"
)

type renderedVocab struct {
	ConstName  string
	SchemaName string
	Members    []denvocab.Member
}

func parseRenderedDenVocab(t *testing.T, raw []byte) ([]string, map[string]renderedVocab) {
	t.Helper()
	lines := strings.Split(string(raw), "\n")
	var imports []string
	exports := make(map[string]renderedVocab)

	inImports := false
	var current *renderedVocab
	for _, line := range lines {
		switch {
		case line == "import type {":
			inImports = true
		case inImports && line == `} from "./types.ts";`:
			inImports = false
		case inImports:
			trimmed := strings.TrimSpace(line)
			name, ok := strings.CutSuffix(trimmed, ",")
			if !ok || name == "" {
				t.Fatalf("malformed import line %q", line)
			}
			imports = append(imports, name)
		case strings.HasPrefix(line, "export const ") && strings.HasSuffix(line, " = {"):
			constName := strings.TrimSuffix(strings.TrimPrefix(line, "export const "), " = {")
			current = &renderedVocab{ConstName: constName}
		case current != nil && strings.HasPrefix(line, "} as const satisfies Record<string, ") && strings.HasSuffix(line, ">;"):
			schemaName := strings.TrimSuffix(strings.TrimPrefix(line, "} as const satisfies Record<string, "), ">;")
			current.SchemaName = schemaName
			if _, dup := exports[schemaName]; dup {
				t.Fatalf("duplicate rendered export for schema %s", schemaName)
			}
			exports[schemaName] = *current
			current = nil
		case current != nil:
			trimmed := strings.TrimSpace(line)
			key, rest, ok := strings.Cut(trimmed, ": ")
			if !ok || !strings.HasSuffix(rest, ",") {
				t.Fatalf("malformed member line in %s: %q", current.ConstName, line)
			}
			rawVal := strings.TrimSuffix(rest, ",")
			var val string
			if err := json.Unmarshal([]byte(rawVal), &val); err != nil {
				t.Fatalf("unmarshal member value in %s.%s (%q): %v", current.ConstName, key, rawVal, err)
			}
			current.Members = append(current.Members, denvocab.Member{Key: key, Value: val})
		}
	}
	if inImports || current != nil {
		t.Fatalf("unclosed block in rendered vocab output")
	}
	return imports, exports
}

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

	imports, exports := parseRenderedDenVocab(t, got)
	wantImports := []string{
		"CompletionReportDefectCode",
		"EventTopic",
		"LLMCallStatus",
		"SourceEncoding",
	}
	if !reflect.DeepEqual(imports, wantImports) {
		t.Fatalf("imports = %v, want %v", imports, wantImports)
	}
	wantExports := map[string]renderedVocab{
		"CompletionReportDefectCode": {
			ConstName:  "COMPLETION_REPORT_DEFECT_CODE",
			SchemaName: "CompletionReportDefectCode",
			Members: []denvocab.Member{
				{Key: "REPORT_FENCE_UNREADABLE", Value: "REPORT_FENCE_UNREADABLE"},
			},
		},
		"EventTopic": {
			ConstName:  "EVENT_TOPIC",
			SchemaName: "EventTopic",
			Members: []denvocab.Member{
				{Key: "SESSION", Value: "session"},
				{Key: "WATCH_UPDATED", Value: "watch.updated"},
			},
		},
		"LLMCallStatus": {
			ConstName:  "LLM_CALL_STATUS",
			SchemaName: "LLMCallStatus",
			Members: []denvocab.Member{
				{Key: "RUNNING", Value: "running"},
				{Key: "COMPLETED", Value: "completed"},
			},
		},
		"SourceEncoding": {
			ConstName:  "SOURCE_ENCODING",
			SchemaName: "SourceEncoding",
			Members: []denvocab.Member{
				{Key: "UTF_8", Value: "utf-8"},
				{Key: "UTF_16LE_BOM", Value: "utf-16le-bom"},
			},
		},
	}
	if !reflect.DeepEqual(exports, wantExports) {
		t.Fatalf("exports = %+v\nwant    = %+v", exports, wantExports)
	}
	if _, ok := exports["NonEnumObject"]; ok {
		t.Fatalf("non-enum schema should not be emitted")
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

func TestDenVocabCoversAllBundledStringEnums(t *testing.T) {
	t.Parallel()
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	testutil.FailErr(t, "resolve repo root", err)

	openapiRaw, err := os.ReadFile(filepath.Join(repoRoot, "docs", "openapi.yaml"))
	testutil.FailErr(t, "read openapi.yaml", err)

	rendered, err := renderDenVocab(openapiRaw)
	testutil.FailErr(t, "render Den vocab", err)
	imports, exports := parseRenderedDenVocab(t, rendered)
	if len(exports) == 0 {
		t.Fatal("expected rendered OpenAPI string enum schemas")
	}

	importedSet := make(map[string]bool, len(imports))
	for _, name := range imports {
		importedSet[name] = true
	}

	want := denvocabtest.StringEnums(t, openapiRaw)
	for name, values := range want {
		got, ok := exports[name]
		if !ok {
			t.Errorf("rendered Den vocab missing schema %s", name)
			continue
		}
		if !importedSet[name] {
			t.Errorf("rendered Den vocab missing import for schema %s", name)
		}
		wantConst := denvocab.Key(name)
		if got.ConstName != wantConst {
			t.Errorf("Den schema %s const = %q, want %q", name, got.ConstName, wantConst)
		}
		wantMembers, err := denvocab.Members(name, values)
		testutil.FailErr(t, "validate expected members for "+name, err)
		if !reflect.DeepEqual(got.Members, wantMembers) {
			t.Errorf("Den schema %s rendered members = %+v, want %+v", name, got.Members, wantMembers)
		}
	}
	for name := range exports {
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected rendered Den schema %s", name)
		}
	}
}
