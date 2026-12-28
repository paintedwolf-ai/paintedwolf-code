package catalogload

import (
	"path"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/sandbox"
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
	// Every native tool has a schema, and every schema a native tool,
	// operation or serve-boot registration.
	Name:    "tool-schemas-match-the-native-manifest",
	Claim:   "Every native tool has a schema, and every schema a native tool, operation or serve-boot registration.",
	Anchors: []invariants.Anchor{invariants.Dir(schemasDir), invariants.Func("internal/nativemanifest", "Load")},
	Exempt:  schemaOnlyTools,
	Check: func(r *invariants.Run) {
		schemas, cfg := toolSchemas(r), nativeManifest(r)
		native := cfg.AllTools()
		r.Expect(len(native), "native tools")
		for _, name := range native {
			if _, ok := schemas.Tools[name]; !ok {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "native tool %s has no schema in tools/schemas", name)
			}
		}
		for name := range schemas.Tools {
			id := invariants.ID{Call: "check", Finding: "violation", Key: name}
			if !contains(native, name) && !cfg.HasOperation(name) && !r.Exempt(id) {
				r.ReportInput(invariants.InputSite{File: "lycaon/config/packs/painted-wolf/platform/tools/schemas/" + name + ".yaml", Key: name}, id, "tools/schemas entry %s is in no native manifest", name)
			}
		}
	},
}, {
	// Tools a profile names have a static schema, or one built at serve boot.
	Name:    "profile-tools-have-schemas",
	Claim:   "Tools a profile names have a static schema, or one built at serve boot.",
	Anchors: []invariants.Anchor{invariants.Dir(schemasDir), invariants.Func("internal/sandbox", "LoadToolProfiles")},
	Check: func(r *invariants.Run) {
		schemas := toolSchemas(r)
		profiles, err := sandbox.LoadToolProfiles()
		r.Must(err)
		r.Expect(len(profiles), "tool profiles")
		names := map[string]bool{}
		for _, p := range profiles {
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
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "tool profiles name %s, which has no tools/schemas entry", name)
			}
		}
	},
}, {
	// Policy copy renders per occurrence from facts that do not carry the
	// reader's tools, so a handle it cites is a declared evidence kind.
	Name:    "policy-copy-names-declared-evidence-handles",
	Claim:   "Policy copy renders per occurrence from facts that do not carry the reader's tools, so a handle it cites is a declared evidence kind.",
	Anchors: []invariants.Anchor{invariants.Func("internal/evidence", "LoadBinding"), invariants.File("lycaon/config/packs/painted-wolf/platform/guidance/evidence-kinds.yaml")},
	Check: func(r *invariants.Run) {
		binding, err := evidence.ParseBinding(r.Bytes("lycaon/config/packs/painted-wolf/platform/guidance/evidence-kinds.yaml"))
		r.Must(err)
		kinds := binding.KindShapeMap()
		cited := 0
		files := append(r.Glob("lycaon/config/packs/*/*/policy/*.yaml"), r.Glob("lycaon/config/packs/*/*/host/next-steps/*.yaml")...)
		for _, rel := range files {
			for _, m := range policyHandle.FindAllStringSubmatch(r.Text(rel), -1) {
				cited++
				if _, known := kinds[m[1]]; !known && binding.ToolKind(m[1]) != "" {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s names tool %s# as an evidence handle; its kind is %s#", rel, m[1], binding.ToolKind(m[1]))
				}
			}
		}
		r.Expect(cited, "evidence handles in policy copy")
	},
}, {
	// A partial with no include site renders nowhere.
	Name:    "prompt-partials-are-reachable",
	Claim:   "A partial with no include site renders nowhere.",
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
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s/%s has no include site", packRoot, f.Rel)
			}
		}
		r.Expect(partials, "prompt partials")
	},
}}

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
