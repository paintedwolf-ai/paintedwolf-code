package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/closure"
	"github.com/lycaon/lycaon/test/contract/invariants/enumclosure"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

const debugPaths = "lycaon/internal/debugpaths/debugpaths.go"

func TestExtensionDiagnosticsAreGraded(t *testing.T) {
	t.Parallel()
	tc := argumentCase{
		"extension-diagnostics-are-registered-and-graded", "internal/extpacks/diagnostics.go",
		"package extpacks\n\nconst (\n\tDiagA = \"a\"\n\tDiagB = \"b\"\n)\n\nvar allDiagnosticCodes = []string{DiagA, DiagB}\n\nvar diagnosticSeverity = map[string]string{DiagA: \"error\"$}\n",
		"", ", DiagB: \"warning\"", 5, nil,
	}
	tc.checkKey(t, enumclosure.Family, "DiagB")
}

// Reader facts reach templates only through Vars.
func TestPromptVarsComeFromVars(t *testing.T) {
	t.Parallel()
	tc := argumentCase{
		"prompt-vars-through-vars", "internal/kick/render.go",
		"package kick\n\nimport \"github.com/lycaon/lycaon/internal/prompts\"\n\nfunc render(r prompts.Reader) map[string]any { return $ }\n",
		"r.Facts()", "prompts.Vars(r, nil)", 5, map[string]string{
			"lycaon/internal/prompts/reader.go":             "package prompts\n\ntype Reader struct{ facts map[string]any }\n\nfunc (r Reader) Facts() map[string]any { return r.facts }\n\ntype ReaderPublisher struct{}\n\nfunc (p *ReaderPublisher) Project() map[string]any { return nil }\n",
			"lycaon/internal/prompts/reader_facts.go":       "package prompts\n\nfunc buildReaderFacts() map[string]any { return (&ReaderPublisher{}).Project() }\n",
			"lycaon/internal/prompts/reader_facts_vocab.go": "package prompts\n\nfunc Vars(r Reader, occurrence map[string]any) map[string]any { return r.Facts() }\n",
		},
	}
	tc.checkRule(t, invariantstest.Rule(t, forbiddencalls.Family, tc.rule), tc.file+":render:Reader.Facts")
}

// Code moved to another package leaves every form of its old path behind in
// the rules that compare with it.
func TestRulesNameMovedPaths(t *testing.T) {
	t.Parallel()
	const file = "test/contract/invariants/sample/rule.go"
	support := map[string]string{"lycaon/internal/kept/kept.go": "package kept\n\ntype Record struct{}\n"}
	for name, tc := range map[string]struct{ source, bad, good, key string }{
		"directory":           {"var _ = inside(\"$\")", "internal/moved", "internal/kept", "internal/moved"},
		"import path":         {"var _ = from(\"$\")", "github.com/lycaon/lycaon/internal/moved", "github.com/lycaon/lycaon/internal/kept", "internal/moved"},
		"joined constant":     {"const root = \"github.com/lycaon/lycaon/internal/\"\n\nvar _ = from(root + \"$\")", "moved", "kept", "internal/moved"},
		"file in site key":    {"var _ = at(\"$:run\")", "internal/kept/moved.go", "internal/kept/kept.go", "internal/kept/moved.go"},
		"package symbol":      {"var _ = at(\"$\")", "internal/moved.Record", "internal/kept.Record", "internal/moved.Record"},
		"pattern":             {"var _ = matching(\"$\")", "internal/moved/*.go", "internal/kept/*.go", "internal/moved/*.go"},
		"directory of a verb": {"var _ = format(\"$/%s.go\")", "internal/moved", "internal/kept", "internal/moved"},
		"top folder":          {"var _ = from(\"$\")", "github.com/lycaon/lycaon/moved/area", "github.com/lycaon/lycaon/internal/kept", "moved/area"},
		"joined parts":        {"var _ = filepath.Join(configlayout.FindModuleRoot(), \"internal\", \"$\")", "moved", "kept", "internal/moved"},
		"folder in a name":    {"func in() { root := configlayout.FindModuleRoot(); _ = filepath.Join(root, \"internal/$\") }", "moved", "kept", "internal/moved"},
		"added to a folder":   {"var root = configlayout.FindModuleRoot()\n\nvar _ = root + \"/internal/$\"", "moved", "kept", "internal/moved"},
		"another folder":      {"func in(root string) { if root == \"\" { root = $ }; _ = at(root + \"/internal/moved\", \"internal/kept\") }", "\"internal/moved\"", "configlayout.FindModuleRoot()", "internal/moved"},
		"below a folder":      {"var _ = at(\"internal/kept\", filepath.Join($, \"internal\", \"moved\", \"internal/moved\"))", "configlayout.FindModuleRoot()", "packDir()", "internal/moved/internal/moved"},
		"beside a parameter":  {"const dir = \"internal/kept/\"\n\nfunc in(dir string) string { return dir + \"moved.go\" }\n\nvar _ = in(\"$\")", "internal/moved", "internal/kept", "internal/moved"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			line := 3 + strings.Count(tc.source, "\n")
			argumentCase{
				"rules-name-paths-that-exist", file, "package sample\n\n" + tc.source + "\n",
				tc.bad, tc.good, line, support,
			}.checkKey(t, closure.Family, tc.key)
		})
	}
}
