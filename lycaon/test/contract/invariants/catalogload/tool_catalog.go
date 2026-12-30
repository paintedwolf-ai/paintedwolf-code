package catalogload

import (
	"path"
	"regexp"
	"strings"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	packRoot   = "lycaon/config/packs/painted-wolf"
	schemasDir = packRoot + "/platform/tools/schemas"
)

// policyHandle finds a name a policy unit cites as an evidence handle.
var policyHandle = regexp.MustCompile(`(?:^|[^A-Za-z0-9_/.:-])([a-z][a-z0-9_]*)#`)

var pongoInclude = regexp.MustCompile(`\{%\s*include\s+"([^"]+)"`)

var toolCatalog = []invariants.Invariant{{
	Name:    "tool-schemas-match-the-native-manifest",
	Claim:   "Native manifest entries and catalog schemas must agree on available tools.",
	Anchors: []invariants.Anchor{invariants.Dir(schemasDir), invariants.Func("internal/nativemanifest", "Load")},
	Exempt:  schemaOnlyTools,
	Check: func(r *invariants.Run) {
		schemas, cfg := toolSchemas(r), nativeManifest(r)
		native := cfg.AllTools()
		r.Expect(len(native), "native tools")
		for _, name := range native {
			if _, ok := schemas.Tools[name]; !ok {
				r.ReportInput(snib.InputSite{File: schemasDir + "/" + name + ".yaml", Key: "native:" + name}, invariants.ID{Call: "check", Finding: "violation", Key: "native:" + name}, "native tool %s has no schema in tools/schemas", name)
			}
		}
		for name := range schemas.Tools {
			if !contains(native, name) && !cfg.HasOperation(name) {
				r.ReportInput(schemaSite(r, name), invariants.ID{Call: "check", Finding: "violation", Key: schemaSite(r, name).Key}, "tools/schemas entry %s is in no native manifest", name)
			}
		}
	},
}, {
	Name:    "profile-tools-have-schemas",
	Claim:   "Each tool exposed by a profile requires a schema.",
	Anchors: []invariants.Anchor{invariants.Dir(schemasDir), invariants.Func("internal/sandbox", "LoadToolProfiles")},
	Check: func(r *invariants.Run) {
		schemas := toolSchemas(r)
		names := map[string]bool{}
		for _, p := range invariants.ProfileFiles(r) {
			for name, allowed := range p.Tools {
				if allowed {
					names[name] = true
				}
			}
			for _, name := range p.DenyTools {
				names[name] = true
			}
		}
		for name := range names {
			if strings.Contains(name, "*") || strings.HasPrefix(name, "mcp_") || toolcontract.IsCommandOperation(name) {
				continue
			}
			if _, ok := schemas.Tools[name]; !ok {
				r.ReportInput(snib.InputSite{File: schemasDir + "/" + name + ".yaml", Key: name}, invariants.ID{Call: "check", Finding: "violation", Key: name}, "tool profiles name %s, which has no tools/schemas entry", name)
			}
		}
	},
}, {
	// Copy is rendered from facts that do not carry the reader's tools.
	Name:    "policy-copy-names-declared-evidence-handles",
	Claim:   "Policy copy must use the declared evidence kind for each handle.",
	Anchors: []invariants.Anchor{invariants.Func("internal/evidence", "LoadBinding")},
	Check: func(r *invariants.Run) {
		binding, err := evidence.LoadBinding()
		r.Must(err)
		kinds := binding.KindShapeMap()
		cited := 0
		files := append(r.Glob("lycaon/config/packs/*/*/policy/*.yaml"), r.Glob("lycaon/config/packs/*/*/host/next-steps/*.yaml")...)
		for _, rel := range files {
			text := r.Text(rel)
			for _, m := range policyHandle.FindAllStringSubmatchIndex(text, -1) {
				name := text[m[2]:m[3]]
				cited++
				if _, known := kinds[name]; !known && binding.ToolKind(name) != "" {
					r.ReportInput(invariants.TextSite(rel, text, m[2], name), invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s names tool %s# as an evidence handle; its kind is %s#", rel, name, binding.ToolKind(name))
				}
			}
		}
		r.Expect(cited, "evidence handles in policy copy")
	},
}, {
	Name:    "prompt-partials-are-reachable",
	Claim:   "Every shipped prompt partial needs an include site.",
	Anchors: []invariants.Anchor{invariants.Dir(packRoot)},
	Check: func(r *invariants.Run) {
		templates := r.Tree(packRoot, ".md")
		included := map[string]bool{}
		for _, f := range templates {
			for _, m := range pongoInclude.FindAllStringSubmatch(f.Text(), -1) {
				included[m[1]] = true
			}
		}
		partials := 0
		for _, f := range templates {
			if path.Base(path.Dir(f.Rel)) != "partials" {
				continue
			}
			partials++
			if !included["partials/"+path.Base(f.Rel)] {
				r.ReportInput(snib.InputSite{File: packRoot + "/" + f.Rel, Key: path.Base(f.Rel)}, invariants.ID{Call: "check", Finding: "violation", Key: path.Base(f.Rel)}, "%s/%s has no include site", packRoot, f.Rel)
			}
		}
		r.Expect(partials, "prompt partials")
	},
}}

func schemaSite(r *invariants.Run, name string) snib.InputSite {
	files := invariants.Part(r.Corpus, "schema files", func() (map[string]string, error) {
		out := map[string]string{}
		root := path.Dir(schemasDir)
		for _, f := range r.Tree(root, ".yaml", ".yml") {
			if dir := path.Dir(f.Rel); dir == "schemas" || dir == "operation-schemas" {
				out[strings.TrimSuffix(path.Base(f.Rel), path.Ext(f.Rel))] = root + "/" + f.Rel
			}
		}
		return out, nil
	})
	file := files[name]
	return snib.InputSite{File: file, Line: invariants.YAML(r, file).Node.Line, Key: name}
}

func toolSchemas(r *invariants.Run) *toolschema.Config {
	set, err := toolschema.LoadSchemaDir(r.Path(schemasDir))
	r.Must(err)
	r.Expect(len(set.Tools), "tool schemas")
	return set
}

func nativeManifest(r *invariants.Run) nativemanifest.Config {
	cfg, err := nativemanifest.Load()
	r.Must(err)
	return cfg
}

func contains(items []string, item string) bool {
	for _, x := range items {
		if x == item {
			return true
		}
	}
	return false
}

// schemaOnlyTools have schemas but register at serve boot, outside the
// native manifests.
var schemaOnlyTools = []invariants.Exemption{
	{Call: "check", Finding: "violation", Key: "command", Reason: "host shell; registered at serve boot, not native manifest"},
	{Call: "check", Finding: "violation", Key: "command_output", Reason: "background command companion; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "command_stop", Reason: "background command companion; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "held_result", Reason: "held call companion; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "held_stop", Reason: "held call companion; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "fetch_url", Reason: "web research; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "request_decision", Reason: "worker decision escalation; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "message_coordinator", Reason: "worker note to its coordinator; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "record_finding", Reason: "findings feed writer; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "scan_pack", Reason: "scan orchestration; schema built from the live scanner registry at serve boot"},
	{Call: "check", Finding: "violation", Key: "scan_list", Reason: "native scan drill-down; schema registered at serve boot via RegisterScanTools"},
	{Call: "check", Finding: "violation", Key: "scan_summary", Reason: "native scan drill-down; schema registered at serve boot via RegisterScanTools"},
	{Call: "check", Finding: "violation", Key: "scan_query", Reason: "native scan drill-down; schema registered at serve boot via RegisterScanTools"},
	{Call: "check", Finding: "violation", Key: "scan_compare", Reason: "native scan compare; schema registered at serve boot via RegisterScanTools"},
	{Call: "check", Finding: "violation", Key: "update_progress", Reason: "coordinator progress writer; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "web_search", Reason: "web research; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "promote_overlay", Reason: "coordinator overlay surface; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "reject_overlay", Reason: "coordinator overlay surface; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "preview_overlay", Reason: "coordinator overlay surface; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "wait", Reason: "coordinator wait tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "task", Reason: "worker spawn tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "worker_cancel", Reason: "coordinator worker tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "answer_decision", Reason: "coordinator worker decision tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "instruct_worker", Reason: "coordinator worker tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "shelve_overlay", Reason: "coordinator overlay surface; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "worker_history", Reason: "coordinator worker tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "plan_from_blueprint", Reason: "blueprint planning tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "pack_board", Reason: "board tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "read_findings", Reason: "findings tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "read_review", Reason: "board review tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "workflow_advance", Reason: "workflow tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "workflow_transition", Reason: "workflow tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "fanout_plan", Reason: "workflow tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "submit_verdict", Reason: "workflow tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "workflow_catalog_summaries", Reason: "workflow tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "workflow_compose", Reason: "workflow tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "workflow_compose_from_template", Reason: "workflow tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "workflow_persist", Reason: "workflow tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "ask_user", Reason: "coordinator ask_user; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "state_start", Reason: "workflow state tool; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "handoff_release", Reason: "sibling worker coordination; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "handoff_release_all", Reason: "sibling worker coordination; registered at serve boot"},
	{Call: "check", Finding: "violation", Key: "handoff_reserve", Reason: "sibling worker coordination; registered at serve boot"},
}
