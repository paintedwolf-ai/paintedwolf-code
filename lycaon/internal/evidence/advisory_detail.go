package evidence

import "strings"

// KindAdvisoryDetail identifies retained screened detail for an overflowing
// optional inline post-invoke advisory, readable through recall evidence windows.
const KindAdvisoryDetail = "advisory"

// NewAdvisoryDetailRecord builds the structured-event record behind one retained
// advisory detail body. It carries no source path so it never establishes a file
// read observation or line citation.
func NewAdvisoryDetailRecord(ordinal int, sourceTool, detail string, truncated bool) Record {
	var body []string
	if detail != "" {
		body = strings.Split(detail, "\n")
	}
	return Record{
		Handle:     FormatHandle(KindAdvisoryDetail, ordinal),
		Kind:       KindAdvisoryDetail,
		Shape:      ShapeStructuredEvent,
		Fidelity:   FidelityStructured,
		SourceTool: strings.TrimSpace(sourceTool),
		Truncated:  truncated,
		Body:       body,
	}
}
