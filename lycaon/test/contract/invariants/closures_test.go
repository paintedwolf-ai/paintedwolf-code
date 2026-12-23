package invariants_test

import (
	"testing"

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
