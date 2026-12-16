package actioncard

// nouns names what each tool's Ran text is; tools not listed name a target.
// Worker tools state theirs in workerArgParts.
var nouns = map[string]string{
	"command": "command", "verify": "command", "command_output": "command", "command_stop": "command",
	"terminal_open": "command", "terminal_send": "command", "terminal_read": "command", "terminal_snapshot": "command", "terminal_close": "command",
	"read": "path", "held_result": "path", "find": "pattern", "grep": "pattern", "list_dir": "path", "stat": "path", "wc": "path",
	"jq": "query", "diff": "path", "recall": "query", "git_blame": "path", "source_history": "path",
	"survey_repo": "path", "summarize": "path", "write": "path", "edit": "path", "replace_lines": "path", "code_rewrite": "pattern",
	"jq_edit": "path", "move": "path", "copy": "path", "delete": "path", "mkdir": "path", "chmod": "path", "chown": "path",
	"extract_archive": "path", "restore_version": "path",
	"fetch_url": "url", "http_request": "request", "web_search": "query",
	"page_open": "url", "page_act": "target", "page_snapshot": "target", "capture_page": "url", "measure_page": "url", "page_close": "target",
	"view_image": "path", "view_video": "path", "render_view": "target",
	"git_commit": "message", "git_merge": "message", "git_stash": "message",
	"workflow_advance": "transition", "workflow_transition": "transition",
	"skills_read": "skill", "request_tools": "need", "submit_verdict": "phase",
	"scan_summary": "scan", "scan_query": "scan", "scan_compare": "scan", "scan_list": "scan", "scan_pack": "scan",
}

func nounFor(tool string) string {
	if noun, ok := nouns[tool]; ok {
		return noun
	}
	return "target"
}

const maxActionCardRecordPayloadBytes = 16 * 1024

func recallRecordView(args map[string]any) string {
	if args == nil {
		return ""
	}
	rawRecord, exists := args["record"]
	if !exists {
		return ""
	}
	for key := range args {
		if key != "record" {
			return ""
		}
	}
	var rec map[string]any
	switch rv := rawRecord.(type) {
	case map[string]any:
		rec = rv
	case interface{ RawJSONObject() (map[string]any, int) }:
		m, rawBytes := rv.RawJSONObject()
		if rawBytes > maxActionCardRecordPayloadBytes {
			return ""
		}
		rec = m
	default:
		return ""
	}
	if rec == nil {
		return ""
	}
	for key, val := range rec {
		switch key {
		case "view":
		case "params":
			if val != nil {
				if _, ok := val.(map[string]any); !ok {
					return ""
				}
			}
		default:
			return ""
		}
	}
	view, _ := rec["view"].(string)
	return view
}

func recallScanViewPresentation(args map[string]any) (label, noun string, ok bool) {
	switch recallRecordView(args) {
	case "scan.list":
		return "Scan list", "scan", true
	case "scan.summary":
		return "Scan results", "scan", true
	case "scan.findings":
		return "Scan findings", "scan", true
	case "scan.compare":
		return "Compare scans", "scan", true
	default:
		return "", "", false
	}
}
