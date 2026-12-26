package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestSBPLPathRulesInvariant(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "sbpl-path-rules-use-single-encoder")

	encoder := "package confine\n\ntype sbplPathRuleWriter struct{}\nfunc (w *sbplPathRuleWriter) literal(p string) string { return \"(literal (param \\\"P0\\\"))\" }\nfunc (w *sbplPathRuleWriter) subpath(p string) string { return \"(subpath (param \\\"P0\\\"))\" }\n"

	t.Run("accepts paths encoded through sbplPathRuleWriter", func(t *testing.T) {
		t.Parallel()
		files := map[string]string{
			"lycaon/internal/confine/sbpl_paths_darwin.go": encoder,
			"lycaon/internal/confine/rules.go":             "package confine\n\nfunc render(w *sbplPathRuleWriter, p string) string { return \"(allow file-write* \" + w.subpath(p) + \")\" }\n",
		}
		res := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
		invariantstest.Expect(t, res, invariantstest.Passes, 0)
	})

	cases := []struct {
		name  string
		files map[string]string
		file  string
		line  int
	}{
		{
			name: "direct subpath filter outside sbpl_paths.go",
			files: map[string]string{
				"lycaon/internal/confine/sbpl_paths_darwin.go": encoder,
				"lycaon/internal/confine/leak.go":              "package confine\n\nfunc bad(p string) string { return \"(subpath \\\"\" + p + \"\\\")\" }\n",
			},
			file: "internal/confine/leak.go",
			line: 3,
		},
		{
			name: "direct literal filter outside sbpl_paths.go",
			files: map[string]string{
				"lycaon/internal/confine/sbpl_paths_darwin.go": encoder,
				"lycaon/internal/confine/leak.go":              "package confine\n\nfunc bad(p string) string { return \"(allow file-write-data (literal \" + p + \"))\" }\n",
			},
			file: "internal/confine/leak.go",
			line: 3,
		},
		{
			name: "direct param reference outside sbpl_paths.go",
			files: map[string]string{
				"lycaon/internal/confine/sbpl_paths_darwin.go": encoder,
				"lycaon/internal/confine/leak.go":              "package confine\n\nfunc bad() string { return \"(param \\\"P0\\\")\" }\n",
			},
			file: "internal/confine/leak.go",
			line: 3,
		},
		{
			name: "plain sandbox_init call",
			files: map[string]string{
				"lycaon/internal/confine/sbpl_paths_darwin.go": encoder,
				"lycaon/internal/confine/seatbelt_darwin.go":   "package confine\n\n// extern int sandbox_init(const char *p, int f, char **e);\nfunc bad() {}\n",
			},
			file: "internal/confine/seatbelt_darwin.go",
			line: 3,
		},
		{
			name: "Seatbelt profile outside internal/confine",
			files: map[string]string{
				"lycaon/internal/confine/sbpl_paths_darwin.go": encoder,
				"lycaon/internal/other/other.go":               "package other\n\nconst p = \"(version 1)\\n(deny default)\\n\"\n",
			},
			file: "internal/other/other.go",
			line: 3,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule)
			invariantstest.Expect(t, res, invariantstest.Violates, 1)
			invariantstest.ExpectSite(t, res.Violations, tc.file, tc.line, "")
		})
	}
}
