package toolrejection

import "github.com/lycaon/lycaon/internal/toolcontract"

// ShownSource is an exact part of a file that a refusal shows.
type ShownSource struct {
	// Path names the file as the evidence of a reading does.
	Path   string
	Source toolcontract.SourcePin
	// Captured is the whole text, of which Text begins at byte Start.
	Captured            []byte
	Text                string
	Start               int
	FirstLine, LastLine int
	// LeftOut is set when more changed lines follow than are shown.
	LeftOut bool
	// OnlyRemoves is set when the change only took lines away, so that Text holds
	// the lines around the place.
	OnlyRemoves bool
}
