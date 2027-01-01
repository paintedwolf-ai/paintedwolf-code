package hitl

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// RowOperation is the declared operation of a row that the host's records take.
// The action's Tool is then the operation's lasting name.
type RowOperation struct {
	Tier recordrelations.ApprovalTier
	// Title and Text say the act in the words of its card, IfWrong what a
	// mistaken yes leads to.
	Title, Text, IfWrong string
	// ReleasedTools are the tools whose rules and answers hold for the operation.
	ReleasedTools []string
	Files         []NativePathTarget
	// Changes are the prepared contents of the files that the row writes.
	Changes []api.ApprovalFileChange `json:"-"`
}

// FileChanges are the prepared contents that the row writes. A tool call has no row.
func (r *RowOperation) FileChanges() []api.ApprovalFileChange {
	if r == nil {
		return nil
	}
	return slices.Clone(r.Changes)
}

// StandsFor reports whether the row stands for a call of the released tool.
func (r *RowOperation) StandsFor(tool string) bool {
	return r != nil && tool != "" && slices.Contains(r.ReleasedTools, tool)
}

// target is what every card that asks about the row says of it: its words, then
// each file that it reads or writes.
func (r *RowOperation) target() ApprovalTarget {
	lines := []string{firstNonEmpty(r.Text, r.Title)}
	for _, file := range r.Files {
		if file.Write {
			lines = append(lines, CoverageWritesTo(file.Path))
		} else {
			lines = append(lines, CoverageReadsOf(file.Path))
		}
	}
	return ApprovalTarget{Kind: api.ApprovalTargetKindAction, Label: strings.Join(lines, "\n")}
}

// joinRows is the one change that rows make together. It stands for no released
// tool, since an answer about a tool counts for each row alone.
func joinRows(rows []*RowOperation) *RowOperation {
	joined := &RowOperation{}
	var titles, texts []string
	for _, row := range rows {
		joined.Tier = joined.Tier.Harder(row.Tier)
		titles, texts = append(titles, row.Title), append(texts, row.Text)
		joined.IfWrong = joinCapabilityCopy(joined.IfWrong, row.IfWrong)
		for _, file := range row.Files {
			if !slices.Contains(joined.Files, file) {
				joined.Files = append(joined.Files, file)
			}
		}
	}
	joined.Title, joined.Text = strings.Join(uniqueCopy(titles), ", "), strings.Join(texts, "\n")
	return joined
}
