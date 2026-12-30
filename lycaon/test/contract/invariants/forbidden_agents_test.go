package invariants_test

import (
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func boundaryTree(more map[string]string) map[string]string {
	return invariantstest.With(map[string]string{
		"lycaon/cmd/app/main.go":     "package main\nfunc main(){}\n",
		"lycaon/pkg/api/wire.go":     "package api\n",
		"lycaon/config/config.go":    "package config\n",
		"lycaon/test/check/check.go": "package check\n",
	}, more)
}

func checkBoundaries(t *testing.T, table []argumentCase) {
	t.Helper()
	for _, tc := range table {
		t.Run(tc.rule, func(t *testing.T) { tc.check(t) })
	}
}

func TestCaptureBoundaries(t *testing.T) {
	const file = "internal/app/use.go"
	const literal = "package app\nfunc probe(){ _ = $ }\n"
	debug := boundaryTree(map[string]string{
		"lycaon/internal/debugpaths/debug.go": "package debugpaths\nconst FullDebugEnv = \"TOGGLE\"\nfunc Files(){}\nfunc FullDebugEnabled() bool {return true}\nfunc Enabled() bool {return FullDebugEnabled()}\n",
	})
	checkBoundaries(t, []argumentCase{
		{"debug-capture-names-live-in-debugpaths", file, literal, "\"LYCAON_DEBUG_ALL\"", "\"APP_SETTING\"", 2, debug},
		{"no-direct-debug-toggle-getenv", file, "package app\nimport \"os\"; import _ \"github.com/lycaon/lycaon/config\"\nfunc probe(){ os.Getenv(\"LYCAON_\" + \"$\") }\n", "ALL_DEBUG", "ALL_INFO", 3, debug},
		{"overlay-dir-name-has-one-definition", file, literal, strconv.Quote(settingsoverlay.DirName()), "\"other\"", 2, boundaryTree(map[string]string{
			"lycaon/internal/settingsoverlay/basenames.go": "package settingsoverlay\nfunc DirName(){}\n",
		})},
		{"host-markers-have-one-spelling", file, "package app\nfunc probe(){ _ = \"$Rejected:\" }\n", "", "field", 2, map[string]string{
			"lycaon/internal/hostmarker/messages.go": "package hostmarker\n",
		}},
		{"elision-markers-come-from-runeclamp", file, "package app\nfunc probe(text string){ _ = text[:4] + \"$\" }\n", "...", "!", 2, boundaryTree(map[string]string{
			"lycaon/internal/runeclamp/clamp.go": "package runeclamp\nfunc Clamp(){}\n",
		})},
		{"visual-store-has-no-home-paths", "internal/visual/store.go", "package visual\nimport \"os\"\nfunc probe(){ _ = os.$ }\n", "UserHomeDir", "TempDir", 3, nil},
		{"git-one-door", file, literal, "\"/usr/bin/git\"", "\"git\"", 2, boundaryTree(map[string]string{
			"lycaon/internal/gitexec/git.go": "package gitexec\n",
		})},
	})
	gate := argumentCase{"debug-gates-delegate-to-the-chokepoint", "internal/observability/log.go",
		"package observability\nimport d \"github.com/lycaon/lycaon/internal/debugpaths\"\nfunc LogDebugEnabled() bool { return d.$() }\n", "FullDebugEnabled", "Enabled", 3, debug}
	gate.checkKey(t, forbiddencalls.Family, gate.file+":LogDebugEnabled")
}

func TestPromptBoundaries(t *testing.T) {
	const mark = "lycaon/internal/datamark/frame.go"
	const frame = "package datamark\nfunc Frame(){}\nfunc Read(){}\n"
	const clock = "import \"time\"\nfunc probe(){ _ = time.$ }\n"
	const floor = "func probe(){ _ = map[string]bool{\"git\":true,\"$\":true} }\n"
	checkBoundaries(t, []argumentCase{
		{"retrieval-marker-has-one-implementation", "internal/app/use.go", "package app\nfunc probe(){ _ = \"$\" }\n", "⟪", "<", 2, map[string]string{mark: frame}},
		{"tool-handlers-do-not-mark-their-own-output", "internal/tools/handler.go", "package tools\nimport d \"github.com/lycaon/lycaon/internal/datamark\"\nfunc probe(){ _ = d.$ }\n", "Frame", "Read", 3, map[string]string{
			mark: frame, "lycaon/internal/webresearch/read.go": "package webresearch\n", "lycaon/internal/mcp/read.go": "package mcp\n",
		}},
		{"prompt-rendering-has-no-wall-clock-calls", "internal/prompts/read.go", "package prompts\n" + clock, "Now()", "Time{}", 3, nil},
		{"stable-prefix-has-no-silent-invalidators", "internal/coordinator/assembly/tripartite_prompt.go", "package assembly\n" + clock, "Now()", "Time{}", 3, map[string]string{
			"lycaon/internal/coordinator/assembly/targets.go":             "package assembly\ntype turnContextAssembler struct{}\nfunc (turnContextAssembler) prependTransitionInject(){}\nfunc (turnContextAssembler) appendPreHistorySystemInjects(){}\nfunc markPromptCacheBreakpoints(){}\n",
			"lycaon/internal/coordinator/inject/execution_mode_prompt.go": "package inject\n",
		}},
		{"worker-planning-does-not-spawn-through-sessions", "internal/workerplan/run.go", "package workerplan\nfunc probe(s interface{ Prompt(); Send() }){ s.$() }\n", "Prompt", "Send", 2, map[string]string{
			"lycaon/internal/workertopology/spec.go": "package workertopology\n",
		}},
		{"synthesis-evidence-is-not-summarized", "internal/survey/added.go", "package survey\nfunc probe(s interface{ Compact(); Read() }){ s.$() }\n", "Compact", "Read", 2, map[string]string{
			"lycaon/internal/workflow/review/fanout_evidence.go": "package review\n", "lycaon/internal/session/closeoutassembly/synthesis_evidence.go": "package closeoutassembly\n",
		}},
		{"workflow-version-is-not-branched-on", "internal/app/use.go", "package app\nfunc probe(m struct{Version string}){ _ = m.Version == \"$\" }\n", "1.0", "", 2, map[string]string{
			"lycaon/internal/workflow/definition/manifest.go": "package definition\n", "lycaon/internal/coordinator/anchor/binding.go": "package anchor\n",
		}},
		{"no-program-name-floor-under-settings", "internal/settings/floor.go", "package settings\n" + floor, "tar", "mcp.tar", 2, nil},
		{"no-program-name-floor-under-confine-and-project", "internal/confine/floor.go", "package confine\n" + floor, "tar", "mcp.tar", 2, map[string]string{
			"lycaon/internal/project/project.go": "package project\n",
		}},
	})
	surface := argumentCase{"coordinator-flow-surface-literal-containment", "internal/coordinator/surface/extra.go", "package surface\nfunc probe(){ _ = \"$\" }\n", "added_surface", "dispatch", 2, map[string]string{
		hostConfig + "coordinator-surfaces.yaml": "added_surface: {mode_ref: added-mode}\n",
	}}
	surface.checkKey(t, forbiddencalls.Family, surface.file)
}

func TestCoordinatorBoundaries(t *testing.T) {
	checkBoundaries(t, []argumentCase{
		{"match-context-workflow-through-run-match", "internal/coordinator/anchor/extra.go",
			"package anchor\ntype MatchContext struct{Workflow, Phase string}\nfunc RunMatch(){}\nfunc probe(){ _ = MatchContext{$:\"one\"} }\n", "Workflow", "Phase", 4, nil},
		{"publish-message-append-uses-the-stamped-copy", "internal/session/store/store.go",
			"package store\nimport \"github.com/lycaon/lycaon/internal/events\"\ntype sqlTranscript struct{}\nfunc (sqlTranscript) AppendMessages(int,int,...int){}\nfunc probe(s sqlTranscript,p events.Publisher, m int, msgs []int){ s.AppendMessages(1,2,m); p.PublishMessageAppend(1,2,3,$) }\n",
			"m", "msgs[0]", 5, map[string]string{"lycaon/internal/events/messages.go": "package events\ntype Publisher struct{}\nfunc (Publisher) PublishMessageAppend(int,int,int,int){}\n"}},
	})
	sleep := argumentCase{"sleep-deadline-writes-stay-in-the-lease-funnel", "internal/coordinator/loopwake/deadline.go",
		"package loopwake\ntype state struct{armed bool; until, start int}\nfunc probe(s *state){ s.$ = 0 }\n", "until", "start", 3, nil}
	sleep.check(t)
	lock := argumentCase{"runtime-methods-release-deps-mu-before-engine-calls", "internal/coordinator/runtime.go",
		"package coordinator\nimport \"sync\"\ntype engine struct{}\nfunc (engine) Call(){}\ntype Runtime struct{ depsMu sync.Mutex; added engine }\nfunc (r *Runtime) probe(){ r.depsMu.Lock(); $ }\n",
		"r.added.Call(); r.depsMu.Unlock()", "r.depsMu.Unlock(); r.added.Call()", 6, nil}
	lock.checkKey(t, forbiddencalls.Family, lock.file+":(*Runtime).probe")
}

func TestAgentBoundaries(t *testing.T) {
	const catalog = "lycaon/internal/extpacks/catalog.go"
	const read = "package app\nimport e \"github.com/lycaon/lycaon/internal/extpacks\"\nfunc probe(){ _ = e.$ }\n"
	const declarations = "package extpacks\nfunc Active(){}\nfunc KindDirs(){}\nfunc DiscoverEffective(){}\nfunc DiscoverStock(){}\nfunc DiscoverStockContent(){}\nfunc Read(){}\n"
	const app = "internal/app/setup.go"
	checkBoundaries(t, []argumentCase{
		{"agent-adapters-reach-files-through-the-door", "internal/tools/native/files.go", "package native\nimport \"os\"\nfunc probe(){ _ = os.$ }\n", "ReadFile", "TempDir", 3, map[string]string{
			"lycaon/internal/fseffect/open.go": "package fseffect\n", "lycaon/internal/tools/projectpaths/paths.go": "package projectpaths\n",
			"lycaon/internal/httpaction/client.go": "package httpaction\n", "lycaon/internal/commandprogram/tool.go": "package commandprogram\n",
		}},
		{"prompts-load-tool-profiles-through-declared-profiles", "internal/prompts/profile.go",
			"package prompts\nimport s \"github.com/lycaon/lycaon/internal/sandbox\"\nfunc declaredToolProfiles(){}\nfunc probe(){ $() }\n",
			"s.LoadToolProfiles", "declaredToolProfiles", 4, map[string]string{"lycaon/internal/sandbox/profile.go": "package sandbox\nfunc LoadToolProfiles(){}\nfunc LoadToolProfilesWithCatalog(){}\n"}},
		{"session-execution-never-calls-declared-reader", "internal/session/prompts.go",
			"package session\nimport p \"github.com/lycaon/lycaon/internal/prompts\"\nfunc probe(){ _ = p.$ }\n", "DeclaredReader", "Reader", 3, map[string]string{
				"lycaon/internal/prompts/reader.go": "package prompts\nfunc DeclaredReader(){}\nfunc Reader(){}\n", "lycaon/internal/coordinator/core.go": "package coordinator\n",
				"lycaon/internal/app/sessions/read.go": "package sessions\n", "lycaon/internal/toolexecution/tool.go": "package toolexecution\n",
			}},
		{"reach-marks-produced-by-reader-held", app, "package app\nimport tc \"github.com/lycaon/lycaon/internal/toolcontract\"\nfunc probe(){ _ = tc.$ }\n", "ReachMarks", "ReachCommandMutation", 3, boundaryTree(map[string]string{
			"lycaon/internal/toolcontract/reach.go": "package toolcontract\nfunc ReachMarks(){}\nconst ReachCommandMutation = 1\nconst ReachCommandExternalExec = 2\nconst ReachCommandNetworkEgress = 3\n",
		})},
	})
	for _, tc := range []argumentCase{
		{"extpacks-active-only-at-device-boundaries", app, read, "Active", "Read", 3, boundaryTree(map[string]string{catalog: declarations})},
		{"pack-content-loaders-compile-from-catalog-bytes", app, read, "KindDirs", "Read", 3, boundaryTree(map[string]string{catalog: declarations})},
	} {
		t.Run(tc.rule, func(t *testing.T) { tc.checkKey(t, forbiddencalls.Family, tc.file) })
	}
}

func TestLaunchBoundaries(t *testing.T) {
	checkBoundaries(t, []argumentCase{
		{"agent-effects-through-their-doors", "internal/tools/native/tool.go", "package native\nimport \"net/http\"\nfunc probe(){ _ = http.$ }\n", "DefaultClient", "StatusOK", 3, map[string]string{
			"lycaon/internal/exec/launch.go": "package exec\nfunc HostLaunch(){}\n", "lycaon/internal/gitexec/git.go": "package gitexec\nfunc WithHostPurpose(){}\n",
			"lycaon/internal/outboundhttp/client.go": "package outboundhttp\n", "lycaon/internal/toolexecution/use.go": "package toolexecution\n",
			"lycaon/internal/webresearch/use.go": "package webresearch\n", "lycaon/internal/httpaction/use.go": "package httpaction\n", "lycaon/internal/commandprogram/use.go": "package commandprogram\n",
		}},
	})
	dirs := func(names []string, body string) map[string]string {
		files := map[string]string{}
		for _, name := range names {
			files["lycaon/internal/"+name+"/platform.go"] = body
		}
		return files
	}
	consumers := dirs([]string{"app/localmodels", "browser", "commandsurface", "commandprogram", "extpacks", "logview", "portablepython", "projectroot", "pythonruntime", "scan/drivers/library", "tools", "toolhost"}, "package example\n")
	consumer := argumentCase{"command-environment-platform-code-lives-in-adapters", "internal/tools/platform.go", "package example\nimport \"runtime\"\nfunc probe(){ _ = runtime.$ }\n", "GOOS", "Version", 3, consumers}
	consumer.check(t)
	const platform = "package example\nimport \"runtime\"\nvar _ = runtime.GOOS\n"
	adapters := dirs([]string{"confine", "configlayout", "descriptors", "desktoptrash", "exec", "fseffect", "fspath", "gitcredential", "hostos", "hostprocess", "httpclient", "lineage", "nixgeneration", "osprocess", "pythonnative", "socketref"}, platform)
	rule := invariantstest.Rule(t, forbiddencalls.Family, "platform-adapter-declaration-is-current")
	for _, pair := range []struct {
		source string
		want   invariantstest.Outcome
	}{{"package example\n", invariantstest.Violates}, {platform, invariantstest.Passes}} {
		t.Run(rule.Name+"/"+pair.want.String(), func(t *testing.T) {
			files := invariantstest.With(adapters, map[string]string{"lycaon/internal/hostos/platform.go": pair.source})
			c := invariantstest.Fixture(t, files)
			defer c.Close()
			result := invariants.Evaluate(c, rule)
			invariantstest.Expect(t, result, pair.want, 1)
			if pair.want == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/hostos", 0, 0, invariants.ID{Call: "check", Finding: "violation", Key: "hostos"})
			}
		})
	}
}
