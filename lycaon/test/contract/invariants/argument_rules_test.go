package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

type argumentCase struct {
	rule, file, source string
	bad, good          string
	line               int
	support            map[string]string
}

func (tc argumentCase) check(t *testing.T) {
	t.Helper()
	rule := invariantstest.Bare(invariantstest.Rule(t, forbiddencalls.Family, tc.rule))
	for _, pair := range []struct {
		value string
		want  invariantstest.Outcome
	}{{tc.bad, invariantstest.Violates}, {tc.good, invariantstest.Passes}} {
		t.Run(pair.want.String(), func(t *testing.T) {
			t.Parallel()
			files := invariantstest.With(tc.support, map[string]string{
				"lycaon/" + tc.file: strings.Replace(tc.source, "$", pair.value, 1),
			})
			c := invariantstest.Fixture(t, files)
			defer c.Close()
			result := invariants.Evaluate(c, rule)
			invariantstest.Expect(t, result, pair.want, 1)
			if pair.want == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, tc.file, tc.line, tc.file+":probe")
			}
		})
	}
}

func TestLookupAndWriteArguments(t *testing.T) {
	t.Parallel()
	const lookup = "program-lookups-use-the-resolved-path"
	const write = "no-hardcoded-agents-md-writes"
	const file = "internal/app/use.go"
	exec := map[string]string{
		"lycaon/internal/exec/path.go": "package exec\nfunc LookPath() {}\nfunc EffectivePathValue() {}\n",
	}
	writers := map[string]string{
		"lycaon/internal/fseffect/replace.go":       "package fseffect\n",
		"lycaon/internal/approvalregistry/write.go": "package approvalregistry\nfunc WriteFile(string, []byte) error { return nil }\n",
		"lycaon/internal/layeredfs/core.go":         "package layeredfs\ntype Core struct{}\ntype QualifiedPath struct{RootID, Rel string}\nfunc (Core) WriteFile(QualifiedPath, []byte, int) {}\n",
		"lycaon/internal/blobcache/blob.go":         "package blobcache\nfunc WriteFile(string, string, []byte, int, any) {}\n",
	}
	for name, tc := range map[string]argumentCase{
		"named key":           {lookup, file, "package app\nimport env \"os\"\nconst key = \"$\"\nfunc probe() { env.Getenv(key) }\n", "PATH", "HOME", 4, exec},
		"joined path":         {write, file, "package app\nimport (\"os\"; p \"path/filepath\")\nconst leaf = \"$\"\nfunc probe(dir string) { os.WriteFile(p.Join(dir, leaf), nil, 0600) }\n", "AGENTS.md", "AGENTS.md.bak", 4, writers},
		"constant path":       {write, file, "package app\nimport \"os\"\nconst dest = \"dir/\" + \"$\"\nfunc probe() { os.WriteFile(dest, nil, 0600) }\n", "AGENTS.md", "MYAGENTS.md", 4, writers},
		"dynamic directory":   {write, file, "package app\nimport \"os\"\nfunc probe(dir string) { os.WriteFile(dir+\"/$\", nil, 0600) }\n", "AGENTS.md", "README.md", 3, writers},
		"unrelated writer":    {write, file, "package app\nimport \"os\"\ntype other struct{}\nfunc (other) WriteFile(string, []byte, int) {}\nfunc probe() { _ = os.Args; $.WriteFile(\"AGENTS.md\", nil, 0600) }\n", "os", "other{}", 5, writers},
		"layered destination": {write, file, "package app\nimport fs \"github.com/lycaon/lycaon/internal/layeredfs\"\nfunc probe(c fs.Core) { c.WriteFile(fs.QualifiedPath{Rel: \"$\"}, nil, 0600) }\n", "AGENTS.md", "README.md", 3, writers},
		"cache entry":         {write, file, "package app\nimport cache \"github.com/lycaon/lycaon/internal/blobcache\"\nfunc probe(dir string) { cache.WriteFile(dir, \"$\", nil, 42, nil) }\n", "AGENTS.md", "README.md", 3, writers},
		"survey helper":       {"survey-walks-use-the-shared-primitive", "internal/sandbox/survey_walk.go", "package sandbox\nimport \"path/filepath\"\nfunc SurveyWalk() {}\nfunc probe() { _ = filepath.$ }\n", "WalkDir", "Base", 4, nil},
	} {
		t.Run(name, tc.check)
	}
}
