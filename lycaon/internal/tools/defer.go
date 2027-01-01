package tools

import "github.com/lycaon/lycaon/internal/toolcontract"

// SchemaActivation is the per-session set of loaded schemas: request_tools
// writes it and the prompt loop offers what it holds. The coordinator's turn
// load ledger implements it.
type SchemaActivation interface {
	// Active returns the loaded tool names for sessionID, or nil.
	Active(sessionID string) map[string]bool
	// Activate records names as loaded for sessionID; need is the text
	// request_tools resolved, kept for the receipt. It returns the names that
	// the next request offers as loaded.
	Activate(sessionID string, names []string, need string) []string
}

// HideSkillsReadWhenEmpty drops skills_read when the compiled skill catalog is empty.
func HideSkillsReadWhenEmpty(metas []ToolMeta, skillCount int) []ToolMeta {
	if skillCount > 0 {
		return metas
	}
	out := make([]ToolMeta, 0, len(metas))
	for _, meta := range metas {
		if meta.Name == toolcontract.ToolSkillsRead {
			continue
		}
		out = append(out, meta)
	}
	return out
}
