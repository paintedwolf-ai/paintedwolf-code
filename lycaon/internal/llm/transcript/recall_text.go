package transcript

import (
	"strings"

	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

// projectRecallText keeps recorded bytes outside the recovery metadata envelope.
func projectRecallText(message api.Message, part api.MessageContentPart, parts []api.MessageContentPart) []api.MessageContentPart {
	handles, body := resultHandles(message, part.Content)
	projected, ok := toolpresentation.ProjectRecall(body)
	if !ok {
		return parts
	}
	return recallParts(part, handles, projected.Metadata, projected.Sources, projected.Suffix)
}

func recallParts(part api.MessageContentPart, handles []string, metadata []byte, sources []string, suffix string) []api.MessageContentPart {
	out := make([]api.MessageContentPart, 0, len(sources)+1)
	part.Source = "recall_metadata"
	part.Content = strings.Join(append(handles, string(metadata)), "\n")
	out = append(out, part)
	for _, source := range sources {
		fence := sourceFence(source)
		part.Source = "recorded"
		part.Content = fence + "\n" + source + "\n" + fence
		out = append(out, part)
	}
	if strings.TrimSpace(suffix) != "" {
		part.Source = "result_suffix"
		part.Content = suffix
		out = append(out, part)
	}
	return out
}
