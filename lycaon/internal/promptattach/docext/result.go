package docext

// Result is the output of a single document extraction.
type Result struct {
	Text string
	// UnitCount is the page, slide, or sheet count.
	UnitCount int
	// UnitsRead is how many of the units Text covers, counted from the first.
	UnitsRead int
	// TextCut marks text that ended at the extraction bound.
	TextCut bool
	// ScannedNoText marks a document without native text.
	ScannedNoText bool
}
