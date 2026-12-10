package evidence

import "strings"

// KindWatchMatch is a match a watch reported and delivered to a session.
// It proves the watch reported the match, not what its subject holds.
const KindWatchMatch = "watch_match"

// NewWatchMatchRecord builds the structured-event record behind one delivered
// watch match. It has no path, so a watch report never counts as an observation
// of a file or supports a line coordinate. Its body is the delivered match so
// recall can serve it after the watch block leaves the prompt.
func NewWatchMatchRecord(ordinal int, delivered string) Record {
	var body []string
	if delivered != "" {
		body = strings.Split(delivered, "\n")
	}
	return Record{
		Handle:   FormatHandle(KindWatchMatch, ordinal),
		Kind:     KindWatchMatch,
		Shape:    ShapeStructuredEvent,
		Fidelity: FidelityStructured,
		Body:     body,
	}
}
