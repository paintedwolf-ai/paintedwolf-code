package worker

import (
	"context"

	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// landedTexts are the files whose content the landing changed.
func landedTexts(plans []promoteMutation) []api.LandedText {
	var out []api.LandedText
	for _, plan := range plans {
		if plan.noop || plan.notFile || !plan.targetExists {
			continue
		}
		out = append(out, api.LandedText{Path: plan.path, Before: plan.original, Existed: plan.originalExists, After: plan.target})
	}
	return out
}

// reportLandedTexts has the syntax of the landed files checked for the result.
// A file that is not text has none.
func reportLandedTexts(ctx context.Context, tctx tools.ToolContext, files []api.LandedText) {
	decode := func(raw []byte) (string, bool) {
		text, _, err := textfile.Decode(raw, textfile.LimitsForRaw(promoteConflictMaxFileBytes))
		return text, err == nil
	}
	for _, file := range files {
		after, ok := decode(file.After)
		if !ok {
			continue
		}
		var before syntaxhealth.Before
		if file.Existed {
			text, ok := decode(file.Before)
			before = syntaxhealth.Before{Text: text, Exists: ok, Unknown: !ok}
		}
		tctx.LandedText(ctx, file.Path, before, after)
	}
}
