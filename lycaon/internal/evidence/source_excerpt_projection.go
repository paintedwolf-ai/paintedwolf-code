package evidence

import (
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"
)

// providerExcerptBodies selects the source text shown in the tool's provider projection.
func providerExcerptBodies(rec Record) (bodies []string, sourceVersion bool) {
	if !toolcontract.IsClass(rec.SourceTool, toolcontract.ClassSourceExcerptProjection) {
		return rec.Body, false
	}
	switch rec.SourceTool {
	case toolcontract.RecordedRecall:
		for _, body := range rec.Body {
			if projected, ok := toolpresentation.ProjectRecall(body); ok {
				bodies = append(bodies, projected.Sources...)
				bodies = append(bodies, projected.Snippets...)
			} else {
				bodies = append(bodies, body)
			}
		}
	case toolcontract.ToolSourceHistory:
		for _, body := range rec.Body {
			if projected, ok := toolpresentation.ProjectSourceHistoryVersion(body); ok {
				bodies = append(bodies, projected.Text)
				sourceVersion = true
			} else {
				bodies = append(bodies, body)
			}
		}
	default:
		bodies = rec.Body
	}
	return bodies, sourceVersion
}

func sourceHistoryLineIndex(rec Record, path string) (map[int]string, bool) {
	var lines map[int]string
	var projected bool
	for _, body := range rec.Body {
		version, ok := toolpresentation.ProjectSourceHistoryVersion(body)
		if !ok {
			continue
		}
		projected = true
		if NormalizeLedgerPath(version.Path) != path {
			continue
		}
		if lines == nil {
			lines = make(map[int]string)
		}
		for offset, line := range strings.Split(version.Text, "\n") {
			lines[version.Start+offset] = line
		}
	}
	return lines, projected
}
