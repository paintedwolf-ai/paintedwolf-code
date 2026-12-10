package sourcecomparison

import "github.com/lycaon/lycaon/pkg/api"

// displayModeSpec declares how one display mode lays out comparison rows.
type displayModeSpec struct {
	// Side keeps only rows that have a line on that side; empty keeps both.
	Side api.SourceComparisonLineSide
	// Folds collapses unchanged runs outside expanded folds.
	Folds bool
	// Paired shows each paired insertion beside its deletion instead of on its own row.
	Paired bool
}

// displayModes is the one definition of each display mode's layout; a mode
// with no entry is refused.
var displayModes = map[api.SourceComparisonDisplayMode]displayModeSpec{
	api.SourceComparisonDisplayModeChanges: {Folds: true},
	api.SourceComparisonDisplayModeSplit:   {Folds: true, Paired: true},
	api.SourceComparisonDisplayModeFull:    {},
	api.SourceComparisonDisplayModeBefore:  {Side: api.SourceComparisonLineSideBefore},
	api.SourceComparisonDisplayModeAfter:   {Side: api.SourceComparisonLineSideAfter},
}

// ValidDisplayMode reports whether mode has a declared layout.
func ValidDisplayMode(mode api.SourceComparisonDisplayMode) bool {
	_, ok := displayModes[mode]
	return ok
}

// hidden reports whether the layout leaves row out.
func (spec displayModeSpec) hidden(row planRow) bool {
	switch spec.Side {
	case api.SourceComparisonLineSideBefore:
		return row.BeforeLine == 0
	case api.SourceComparisonLineSideAfter:
		return row.AfterLine == 0
	}
	return spec.Paired && row.Kind == api.SourceReaderRowKindInsert && row.peer >= 0
}
