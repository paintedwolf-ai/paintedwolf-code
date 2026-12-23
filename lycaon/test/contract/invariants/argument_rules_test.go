package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

// argumentCase swaps one $ in a module-relative Go file. Support files
// use repository-relative paths. The ordinary site is file:probe.
type argumentCase struct {
	rule, file, source string
	bad, good          string
	line               int
	support            map[string]string
}

func (tc argumentCase) run(t *testing.T, name string) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		t.Parallel()
		tc.check(t)
	})
}

func (tc argumentCase) check(t *testing.T) {
	t.Helper()
	tc.checkFamily(t, forbiddencalls.Family)
}

func (tc argumentCase) checkFamily(t *testing.T, family invariants.Family) {
	t.Helper()
	tc.checkKey(t, family, tc.file+":probe")
}

func (tc argumentCase) checkKey(t *testing.T, family invariants.Family, key string) {
	t.Helper()
	if !strings.Contains(tc.source, "$") || tc.bad == tc.good {
		t.Fatalf("%s needs a distinct seed and control", tc.rule)
	}
	tc.checkRule(t, invariantstest.Bare(invariantstest.Rule(t, family, tc.rule)), key)
}

func (tc argumentCase) checkRule(t *testing.T, rule invariants.Invariant, key string) {
	t.Helper()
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
				invariantstest.ExpectSite(t, result.Violations, tc.file, tc.line, key)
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
	survey := map[string]string{
		"lycaon/internal/tools/native/native.go": "package native\n",
		"lycaon/internal/repomap/map.go":         "package repomap\n",
		"lycaon/internal/workspace/work.go":      "package workspace\n",
	}
	for name, tc := range map[string]argumentCase{
		"named key":           {lookup, file, "package app\nimport env \"os\"\nconst key = \"$\"\nfunc probe() { env.Getenv(key) }\n", "PATH", "HOME", 4, exec},
		"joined path":         {write, file, "package app\nimport (\"os\"; p \"path/filepath\")\nconst leaf = \"$\"\nfunc probe(dir string) { os.WriteFile(p.Join(dir, leaf), nil, 0600) }\n", "AGENTS.md", "AGENTS.md.bak", 4, writers},
		"constant path":       {write, file, "package app\nimport \"os\"\nconst dest = \"dir/\" + \"$\"\nfunc probe() { os.WriteFile(dest, nil, 0600) }\n", "AGENTS.md", "MYAGENTS.md", 4, writers},
		"dynamic directory":   {write, file, "package app\nimport \"os\"\nfunc probe(dir string) { os.WriteFile(dir+\"/$\", nil, 0600) }\n", "AGENTS.md", "README.md", 3, writers},
		"unrelated writer":    {write, file, "package app\nimport \"os\"\ntype other struct{}\nfunc (other) WriteFile(string, []byte, int) {}\nfunc probe() { _ = os.Args; $.WriteFile(\"AGENTS.md\", nil, 0600) }\n", "os", "other{}", 5, writers},
		"other platform":      {write, file, "//go:build plan9\n\npackage app\nimport \"os\"\nfunc probe(root *os.Root) { root.WriteFile(\"$\", nil, 0600) }\n", "AGENTS.md", "README.md", 5, writers},
		"layered destination": {write, file, "package app\nimport fs \"github.com/lycaon/lycaon/internal/layeredfs\"\nfunc probe(c fs.Core) { c.WriteFile(fs.QualifiedPath{Rel: \"$\"}, nil, 0600) }\n", "AGENTS.md", "README.md", 3, writers},
		"cache entry":         {write, file, "package app\nimport cache \"github.com/lycaon/lycaon/internal/blobcache\"\nfunc probe(dir string) { cache.WriteFile(dir, \"$\", nil, 42, nil) }\n", "AGENTS.md", "README.md", 3, writers},
		"survey helper":       {"survey-walks-use-the-shared-primitive", "internal/sandbox/survey_walk.go", "package sandbox\nimport \"path/filepath\"\nfunc SurveyWalk() {}\nfunc probe() { _ = filepath.$ }\n", "WalkDir", "Base", 4, survey},
	} {
		tc.run(t, name)
	}
}

func TestConstantArguments(t *testing.T) {
	t.Parallel()
	const api = "internal/api/use.go"
	for name, tc := range map[string]argumentCase{
		"query": {
			"api-handlers-use-no-forbidden-query-keys", api,
			`package api
import "net/url"
const key = "$"
func probe(u *url.URL) { u.Query().Get(key) }
`, "project", "project_id", 4, nil,
		},
		"field": {
			"api-query-diagnostics-name-one-field", api,
			`package api
import "github.com/lycaon/lycaon/internal/api/httpio"
const field = "$"
func probe(r *httpio.Responder) { r.InvalidQueryParam(nil, field, "") }
`, "project,session", "project_id", 4, map[string]string{
				"lycaon/internal/api/httpio/response.go": "package httpio\ntype Responder struct{}\nfunc (*Responder) InvalidQueryParam(any, string, string) {}\n",
			},
		},
		"route parameter": {
			"composite-id-path-params-are-read-decoded", api,
			`package api
import chi "github.com/go-chi/chi/v5"
const param = "$"
func probe() { chi.URLParam(nil, param) }
`, "pack_id", "project_id", 4, map[string]string{
				"lycaon/go.mod":                        invariantstest.FixtureModule + "require github.com/go-chi/chi/v5 v5.0.0\nreplace github.com/go-chi/chi/v5 => ../chi\n",
				"chi/go.mod":                           "module github.com/go-chi/chi/v5\n\ngo 1.26\n",
				"chi/params.go":                        "package chi\nfunc URLParam(any, string) string { return \"\" }\n",
				"lycaon/internal/api/httpio/params.go": "package httpio\nfunc EncodedPathID() {}\n",
			},
		},
		"phase": {
			"loop-wake-does-not-key-on-phase-names", "internal/coordinator/loopwake/wake.go",
			`package loopwake
const phase = "planning"
func probe(run struct{ CurrentPhase, Other string }) bool { return phase == run.$ }
`, "CurrentPhase", "Other", 3, nil,
		},
		"visual": {
			"visual-durable-path-has-no-heuristics", "internal/visual/use.go",
			`package visual
import "strings"
const marker = "$"
func probe(s string) { strings.Contains(s, marker) }
`, "page failed", "image/png", 4, map[string]string{
				"lycaon/internal/report/r.go":   "package report\n",
				"lycaon/internal/guidance/g.go": "package guidance\n",
				"lycaon/internal/api/a.go":      "package api\n",
			},
		},
		"dot": {
			"dot-path-reads-have-one-authority", "internal/app/dot.go",
			`package app
import "strings"
const sep = "$"
func probe(s string, m any) { strings.Split(s, sep); _ = m.(map[string]any) }
`, ".", "/", 4, map[string]string{
				"lycaon/internal/conditions/get.go": "package conditions\nfunc DotPathGet() {}\n",
			},
		},
		"overlay": {
			"settings-overlay-basenames-are-registered", "internal/settings/use.go",
			`package settings
import "path/filepath"
const dir, base = ".paintedwolf", "$"
func probe(root string) { filepath.Join(root, dir, base) }
`, "unknown.yaml", "limits.yaml", 4, map[string]string{
				"lycaon/internal/settingsoverlay/a.go":  "package settingsoverlay\nfunc SettingsOverlayBasenames() {}\n",
				"lycaon/internal/mcp/a.go":              "package mcp\n",
				"lycaon/internal/llm/a.go":              "package llm\n",
				"lycaon/internal/standingpatterns/a.go": "package standingpatterns\n",
			},
		},
		"browser": {
			"browser-never-resolves-from-path", "internal/browser/use.go",
			`package browser
import "os/exec"
func probe() { _ = exec.$ }
`, "LookPath", "Command", 3, map[string]string{
				"lycaon/internal/browserengine/b.go": "package browserengine\n",
			},
		},
	} {
		tc.run(t, name)
	}
}

func TestToolResultRouting(t *testing.T) {
	t.Parallel()
	const probe = `if strings.Contains(content, marker) { return "truncate" }`
	const dispatch = `
 if chunk.Kind == ChunkKindToolResult { return "spill" }
 return c.nonToolStrategy(content)
}
func (c ChunkCompactor) nonToolStrategy(content string) string {
`
	tc := argumentCase{
		"no-content-substring-tool-routing", "internal/llm/compaction/chunk_compactor.go",
		`package compaction
import "strings"
type ChunkCompactor struct{}
type chunk struct{ Kind string }
const ChunkKindToolResult = "tool"
const marker = "[compacted "
func (c ChunkCompactor) strategyFor(chunk chunk, content string) string {
 $
 return "summarize"
}
func (ChunkCompactor) CompactChunk() {}
func (ChunkCompactor) compactSpillPointer() {}
func (ChunkCompactor) compactSpillIndex() {}
func (ChunkCompactor) compactStructuredTool() {}
func toolOutputIndex() {}
`, probe + dispatch, dispatch + probe, 8, map[string]string{
			"lycaon/internal/llm/compaction/overlay_promote_chunk.go": "package compaction\n",
			"lycaon/internal/llm/compaction/tool_wire_compact.go":     "package compaction\n",
		},
	}
	tc.checkKey(t, forbiddencalls.Family, tc.file+":strategyFor")
}
